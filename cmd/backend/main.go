package main

import (
	"context"
	"errors"
	"log"
	"net/http"
	"strings"
	"time"

	"sciedu-backend/internal/auth"
	"sciedu-backend/internal/chat"
	"sciedu-backend/internal/config"
	"sciedu-backend/internal/content"
	"sciedu-backend/internal/cors"
	"sciedu-backend/internal/course"
	"sciedu-backend/internal/experiment"
	"sciedu-backend/internal/materials"
	"sciedu-backend/internal/page"
	"sciedu-backend/internal/pagevisit"
	"sciedu-backend/internal/progress"
	"sciedu-backend/internal/question"
	"sciedu-backend/internal/resourcecreate"
	"sciedu-backend/internal/user"

	databaseutil "github.com/NYCU-SDC/summer/pkg/database"
	logutil "github.com/NYCU-SDC/summer/pkg/log"
	middlewareutil "github.com/NYCU-SDC/summer/pkg/middleware"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"go.uber.org/zap"
)

func main() {
	logger, err := initLogger()
	if err != nil {
		log.Fatalf("Failed to initalize logger: %v, exiting...", err)
	}

	logger.Info("Hello, World!")

	cfg, configLogger := config.Load()
	configLogger.FlushToZap(logger)
	if err := cfg.Validate(); err != nil {
		logger.Fatal("Invalid configuration", zap.Error(err))
	}

	err = databaseutil.MigrationUp(cfg.MigrationSource, cfg.DatabaseURL, logger)
	if err != nil {
		logger.Fatal("Failed to run database migration", zap.Error(err))
	}

	pool, err := pgxpool.New(context.Background(), cfg.DatabaseURL)
	if err != nil {
		logger.Fatal("Failed to initialize database pool", zap.Error(err))
	}
	defer pool.Close()

	// Slow uploads hold a connection while reading a request body. Keep them
	// on a bounded pool so they cannot occupy the application's query pool.
	mediaPoolConfig := pool.Config()
	mediaPoolConfig.MinConns = 0
	mediaPoolConfig.MinIdleConns = 0
	mediaPoolConfig.MaxConns = min(mediaPoolConfig.MaxConns, 4)
	mediaPool, err := pgxpool.NewWithConfig(context.Background(), mediaPoolConfig)
	if err != nil {
		logger.Fatal("Failed to initialize media database pool", zap.Error(err))
	}
	defer mediaPool.Close()

	if err = pool.Ping(context.Background()); err != nil {
		logger.Fatal("Failed to connect to database", zap.Error(err))
	}
	mediaPingCtx, cancelMediaPing := context.WithTimeout(context.Background(), 5*time.Second)
	err = mediaPool.Ping(mediaPingCtx)
	cancelMediaPing()
	if err != nil {
		logger.Fatal("Failed to connect to upload database pool", zap.Error(err))
	}

	questionStore := question.NewStore(pool)
	creationRunner := resourcecreate.NewRunner(pool)
	optionService := question.NewOptionService(questionStore, logger)
	questionService := question.NewQuestionService(questionStore, optionService, logger)
	answerService := question.NewAnswerService(questionStore, questionService, logger)
	correctAnswerService := question.NewCorrectAnswerService(questionStore, questionService, logger)
	questionHandler := question.NewHandler(questionService, answerService, correctAnswerService, logger).
		WithQuestionCreation(creationRunner).
		WithSubmission(question.NewAnswerSubmissionOrchestrator(answerService, questionStore, questionStore))
	syncContext, cancelSync := context.WithCancel(context.Background())
	defer cancelSync()
	go question.RunAnswerSynchronization(syncContext, questionStore, logger)
	go content.RunUploadRecovery(syncContext, pool, logger)

	contentQueries := content.New(pool)
	lifecycle := content.NewResourceLifecycle(pool, contentQueries, content.DocumentReferences{})
	go lifecycle.RunCollection(syncContext, logger)
	contentService := content.NewService(contentQueries, logger).WithResourceLifecycle(lifecycle)
	contentHandler := content.NewHandler(contentService, logger).
		WithTextCreation(contentService, creationRunner).
		WithMediaCreation(contentService, resourcecreate.NewUploadRunner(mediaPool))

	chatQueriers := chat.New(pool)
	llmHeaders := make(http.Header)
	if cfg.LLMServiceToken != "" {
		llmHeaders.Set("Authorization", "Bearer "+cfg.LLMServiceToken)
	}
	llmTransport := http.DefaultTransport.(*http.Transport).Clone()
	llmTransport.ResponseHeaderTimeout = 30 * time.Second
	chatProvider := chat.NewProvider(cfg.LLMURL, &http.Client{Transport: llmTransport}, llmHeaders)
	chatStreamHub := chat.NewStreamHub()
	chatService := chat.NewService(pool, chatProvider, chatQueriers, chatStreamHub, logger)
	chatHandler := chat.NewHandler(chatService, logger)
	mux := http.NewServeMux()

	allowOrigins := parseAllowOrigins(cfg.AllowOrigins)
	corsMiddleware := cors.NewMiddleware(logger, allowOrigins)
	middlewareSet := middlewareutil.NewSet(
		corsMiddleware.HandlerFunc,
	)
	authStore := auth.NewStore(pool)
	oauthProvider, err := initGoogleOAuthProvider(cfg)
	if err != nil {
		logger.Fatal("Failed to initialize Google OAuth provider", zap.Error(err))
	}
	authService := auth.NewService(authStore, auth.ServiceConfig{
		Secret:                cfg.Secret,
		Environment:           cfg.Environment,
		OAuthProvider:         oauthProvider,
		RedirectURLAllowlist:  parseAllowOrigins(cfg.AuthRedirectAllowlist),
		RedirectPreviewDomain: cfg.AuthRedirectPreviewDomain,
		BootstrapAdminEmail:   cfg.AuthBootstrapAdminEmail,
	}, logger)
	authHandler := auth.NewHandler(authService, auth.CookieConfig{
		Environment: cfg.Environment,
		Domain:      cfg.AuthCookieDomain,
	}, logger)
	authMiddleware := auth.NewMiddleware(authService, logger)
	protectedMiddlewareSet := middlewareSet.Append(authMiddleware.HandlerFunc)
	authorizer := auth.NewAuthorizer(authStore, logger)
	questionHandler.WithResults(question.NewAnswerResultService(questionStore, questionStore, logger), authStore)

	userStore := user.NewStore(pool)
	userService := user.NewService(userStore, logger)
	userHandler := user.NewHandler(userService, logger)
	experimentStore := experiment.NewStore(pool)
	resourceVisibility := auth.ResourceVisibility{
		Roles: authStore,
		CurrentExperiment: func(ctx context.Context, studentID uuid.UUID) (uuid.UUID, error) {
			current, err := experimentStore.ListCurrentForStudent(ctx, studentID)
			if err != nil || len(current) != 1 {
				return uuid.Nil, err
			}
			return current[0].ID, nil
		},
	}
	visibleResources := content.NewVisibleResources(contentQueries, resourceVisibility, logger)
	contentHandler.WithVisibility(visibleResources)
	questionHandler.WithVisibility(questionStore.Queries, resourceVisibility)
	experimentService := experiment.NewServiceWithRoles(experimentStore, authStore, logger).WithPresetCatalog(chatProvider.PresetIDs)
	experimentHandler := experiment.NewHandler(experimentService, logger)

	materialsStore := materials.NewStore(pool)
	materialsService := materials.NewService(materialsStore, logger).WithPresetCatalog(chatProvider.PresetIDs)

	courseStore := course.NewStore(pool)
	courseService := course.NewService(courseStore, authStore, courseStore, logger)
	courseHandler := course.NewHandler(courseService, materialsService, logger).WithCreation(creationRunner).WithPresetCatalog(chatProvider.PresetIDs)

	pageStore := page.NewStore(pool)
	blockService := page.NewBlockService(pageStore, pageStore, contentService, questionService, logger).
		WithContentReferenceAccess(visibleResources.CheckReference)
	pageService := page.NewPageService(pageStore, blockService, courseService, logger)
	pageHandler := page.NewHandler(pageService, blockService, logger)
	pageVisitStore := pagevisit.NewStore(pool)
	pageVisitService := pagevisit.NewService(pageVisitStore, nil)
	pageVisitHandler := pagevisit.NewHandler(pageVisitService, logger)

	progressStore := progress.NewStore(pool)
	progressService := progress.NewService(progressStore, experimentStore, &progressCourseAccess{courseStore}, nil, logger)
	progressHandler := progress.NewHandler(progressService, logger)

	materialsHandler := materials.NewHandler(materialsService, logger)

	// Health check route
	mux.HandleFunc("GET /api/healthz", func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, err := w.Write([]byte("OK"))
		if err != nil {
			logger.Error("Failed to write response", zap.Error(err))
		}
	})

	authHandler.RegisterRoutes(mux, middlewareSet)
	userHandler.RegisterRoutes(mux, protectedMiddlewareSet, authorizer)
	courseHandler.RegisterRoutes(mux, protectedMiddlewareSet, authorizer)
	experimentHandler.RegisterRoutes(mux, protectedMiddlewareSet, authorizer)
	questionHandler.RegisterRoutes(mux, protectedMiddlewareSet, authorizer)
	contentHandler.RegisterRoutes(mux, protectedMiddlewareSet, authorizer)
	chatHandler.RegisterRoutes(mux, protectedMiddlewareSet, authorizer)
	pageHandler.RegisterRoutes(mux, protectedMiddlewareSet, authorizer)
	pageVisitHandler.RegisterRoutes(mux, protectedMiddlewareSet, authorizer)
	progressHandler.RegisterRoutes(mux, protectedMiddlewareSet, authorizer)
	materialsHandler.RegisterRoutes(mux, protectedMiddlewareSet, authorizer)

	logger.Info("Start listening on port: 8080")

	err = http.ListenAndServe(":8080", middlewareSet.HandlerFunc(mux.ServeHTTP))
	if err != nil {
		panic(err)
	}
}

type progressCourseAccess struct {
	store *course.Store
}

func (a *progressCourseAccess) CheckStudentCourseAccess(ctx context.Context, studentID, courseID uuid.UUID) (progress.CourseAccessDecision, error) {
	decision, err := a.store.CourseForStudent(ctx, studentID, courseID)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return progress.CourseAccessDecision{Found: false}, nil
		}
		return progress.CourseAccessDecision{}, err
	}
	return progress.CourseAccessDecision{Found: true, Allowed: decision.Allowed}, nil
}

func initGoogleOAuthProvider(cfg config.Config) (auth.OAuthProvider, error) {
	googleClientID := cfg.GoogleOAuthClientID
	googleClientSecret := cfg.GoogleOAuthClientSecret
	googleRedirectURL := cfg.GoogleOAuthRedirectURL
	if cfg.GoogleOAuthCredentialsFile != "" {
		credentials, err := auth.LoadGoogleOAuthCredentials(cfg.GoogleOAuthCredentialsFile)
		if err != nil {
			return nil, err
		}
		if googleClientID == "" {
			googleClientID = credentials.ClientID
		}
		if googleClientSecret == "" {
			googleClientSecret = credentials.ClientSecret
		}
		if googleRedirectURL == "" && len(credentials.RedirectURIs) > 0 {
			googleRedirectURL = credentials.RedirectURIs[0]
		}
	}

	if cfg.Environment == auth.EnvironmentDev && googleClientID == "" && googleClientSecret == "" {
		return nil, nil
	}
	if googleClientID == "" && googleClientSecret == "" && googleRedirectURL == "" {
		return nil, nil
	}

	return auth.NewGoogleOAuthProvider(auth.GoogleOAuthConfig{
		ClientID:     googleClientID,
		ClientSecret: googleClientSecret,
		RedirectURL:  googleRedirectURL,
		HTTPClient:   http.DefaultClient,
	})
}

func initLogger() (*zap.Logger, error) {
	var logger *zap.Logger

	logger, err := logutil.ZapProductionConfig().Build()
	if err != nil {
		return nil, err
	}

	defer func() {
		err := logger.Sync()
		if err != nil {
			zap.S().Errorw("Failed to sync logger", zap.Error(err))
		}
	}()

	return logger, nil
}

func parseAllowOrigins(origins string) []string {
	if origins == "" {
		return nil
	}
	parts := strings.Split(origins, ",")
	result := make([]string, 0, len(parts))
	for _, part := range parts {
		trimmed := strings.TrimRight(strings.TrimSpace(part), "/")
		if trimmed != "" {
			result = append(result, trimmed)
		}
	}
	if len(result) == 0 {
		return nil
	}
	return result
}
