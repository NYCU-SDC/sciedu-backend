package chat

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	databaseutil "github.com/NYCU-SDC/summer/pkg/database"
	handlerutil "github.com/NYCU-SDC/summer/pkg/handler"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
	"go.uber.org/zap"
)

type ChatQuerier interface {
	CreateChat(ctx context.Context, arg CreateChatParams) (Chat, error)
	CreateMessage(ctx context.Context, arg CreateMessageParams) (Message, error)
	GetChat(ctx context.Context, id uuid.UUID) (Chat, error)
	GetChatByUser(ctx context.Context, arg GetChatByUserParams) (Chat, error)
	GetMessage(ctx context.Context, id uuid.UUID) (Message, error)
	GetMessageByUser(ctx context.Context, arg GetMessageByUserParams) (Message, error)
	GetMessages(ctx context.Context, chatID uuid.UUID) ([]Message, error)
	UpdateMessage(ctx context.Context, arg UpdateMessageParams) (Message, error)
	UpdateChat(ctx context.Context, arg UpdateChatParams) (Chat, error)
	ListChatsByUser(ctx context.Context, arg ListChatsByUserParams) ([]Chat, error)
	CountChatsByUser(ctx context.Context, userID uuid.UUID) (int64, error)
	DeleteChat(ctx context.Context, arg DeleteChatParams) (int64, error)
}

type ChatService struct {
	db        chatDB
	provider  LLMProvider
	querier   ChatQuerier
	streamHub *StreamHub
	logger    *zap.Logger
}

func normalizePagination(page, pageSize int32) (int32, int32) {
	if page < 1 {
		page = defaultPage
	}
	if pageSize < 1 {
		pageSize = defaultPageSize
	}
	if pageSize > maxPageSize {
		pageSize = maxPageSize
	}
	return page, pageSize
}

type ChatReturn struct {
	ID        uuid.UUID `json:"id"`
	Title     string    `json:"title"`
	CreatedAt time.Time `json:"createdAt"`
	UpdatedAt time.Time `json:"updatedAt"`
}

type MessageReturn struct {
	ErrorCode  string        `json:"errorCode,omitempty"`
	ID         uuid.UUID     `json:"id"`
	Content    string        `json:"content"`
	Parts      []MessagePart `json:"parts,omitempty"`
	Characters []Character   `json:"characters,omitempty"`
	AgentRuns  []AgentRun    `json:"agentRuns,omitempty"`
	Role       MessageRole   `json:"role"`
	PreviousID uuid.UUID     `json:"previousID,omitempty"`
	Status     MessageStatus `json:"status"`
	CreatedAt  time.Time     `json:"createdAt"`
}

type CreateMessageReturn struct {
	Message        MessageReturn `json:"message"`
	ReplyMessageID uuid.UUID     `json:"replyMessageID"`
}

func NewService(db chatDB, provider LLMProvider, querier ChatQuerier, streamHub *StreamHub, logger *zap.Logger) *ChatService {
	return &ChatService{db: db,
		provider:  provider,
		querier:   querier,
		streamHub: streamHub,
		logger:    logger,
	}
}

func (s *ChatService) CreateChat(ctx context.Context, userID uuid.UUID) (uuid.UUID, error) {
	chat, err := s.querier.CreateChat(ctx, CreateChatParams{
		UserID: userID,
		Title:  "",
	})
	if err != nil {
		return uuid.New(), databaseutil.WrapDBError(err, s.logger, "create chat")
	}
	return chat.ID, nil
}

func (s *ChatService) fetchMessages(ctx context.Context, chatID uuid.UUID) ([]MessageReturn, error) {
	return s.messagesFrom(ctx, s.querier, chatID)
}
func (s *ChatService) messagesFrom(ctx context.Context, q ChatQuerier, chatID uuid.UUID) ([]MessageReturn, error) {
	messages, err := q.GetMessages(ctx, chatID)
	if err != nil {
		return nil, databaseutil.WrapDBErrorWithKeyValue(err, "messages", "chat_id", chatID.String(), s.logger, "get messages")
	}
	result := make([]MessageReturn, 0, len(messages))
	for _, msg := range messages {
		ret := MessageReturn{ErrorCode: msg.ErrorCode.String,
			ID:        msg.ID,
			Content:   msg.Content.String,
			Role:      MessageRole(msg.Role),
			Status:    MessageStatus(msg.Status),
			CreatedAt: msg.CreatedAt.Time,
		}
		if msg.PreviousID.Valid {
			ret.PreviousID = uuid.UUID(msg.PreviousID.Bytes)
		}
		if len(msg.AgenticData) > 0 {
			var data AgenticData
			if err := json.Unmarshal(msg.AgenticData, &data); err != nil {
				return nil, fmt.Errorf("decode message agentic data: %w", err)
			}
			ret.Parts = data.Parts
			ret.Characters = data.Cast
			ret.AgentRuns = data.AgentRuns
			ret.Content = visibleText(data.Parts)
		}
		if stream, ok := s.streamHub.GetStream(msg.ID); ok {
			_, content, data, agentic, _ := stream.Get()
			ret.Content = content
			if agentic {
				ret.Parts = data.Parts
				ret.Characters = data.Cast
				ret.AgentRuns = data.AgentRuns
			}
		}
		result = append(result, ret)
	}
	return result, nil
}

func (s *ChatService) GetChat(ctx context.Context, userID uuid.UUID, chatID uuid.UUID) (Chat, []MessageReturn, error) {
	chat, err := s.querier.GetChatByUser(ctx, GetChatByUserParams{
		ID:     chatID,
		UserID: userID,
	})
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return Chat{}, nil, handlerutil.NewNotFoundError("chat", "chat_id", chatID.String(), "")
		}
		return Chat{}, nil, databaseutil.WrapDBErrorWithKeyValue(err, "chat", "chat_id", chatID.String(), s.logger, "get chat")
	}
	if chat.ID == uuid.Nil {
		return Chat{}, nil, handlerutil.NewNotFoundError("chat", "chat_id", chatID.String(), "")
	}
	result, err := s.fetchMessages(ctx, chatID)
	if err != nil {
		return Chat{}, nil, err
	}
	return chat, result, nil
}

func (s *ChatService) ListChats(ctx context.Context, userID uuid.UUID, page, pageSize int32) (ChatPage, error) {
	page, pageSize = normalizePagination(page, pageSize)

	total, err := s.querier.CountChatsByUser(ctx, userID)
	if err != nil {
		return ChatPage{}, databaseutil.WrapDBError(err, s.logger, "count chats by user")
	}

	offset := (page - 1) * pageSize
	chats, err := s.querier.ListChatsByUser(ctx, ListChatsByUserParams{
		UserID: userID,
		Limit:  pageSize,
		Offset: offset,
	})
	if err != nil {
		return ChatPage{}, databaseutil.WrapDBError(err, s.logger, "list chats by user")
	}

	totalItems := int32(total)
	totalPages := int32(0)
	if totalItems > 0 {
		totalPages = (totalItems + pageSize - 1) / pageSize
	}

	items := make([]ChatReturn, 0, len(chats))
	for _, c := range chats {
		items = append(items, ChatReturn{
			ID:        c.ID,
			Title:     c.Title,
			CreatedAt: c.CreatedAt.Time,
			UpdatedAt: c.UpdatedAt.Time,
		})
	}

	return ChatPage{
		Items:       items,
		TotalPages:  totalPages,
		TotalItems:  totalItems,
		CurrentPage: page,
		PageSize:    pageSize,
		HasNextPage: page < totalPages,
	}, nil
}

func (s *ChatService) DeleteChat(ctx context.Context, chatID uuid.UUID, userID uuid.UUID) error {
	rowsAffected, err := s.querier.DeleteChat(ctx, DeleteChatParams{
		ID:     chatID,
		UserID: userID,
	})
	if err != nil {
		return databaseutil.WrapDBErrorWithKeyValue(err, "chat", "chat_id", chatID.String(), s.logger, "delete chat")
	}
	if rowsAffected == 0 {
		return handlerutil.NewNotFoundError("chat", "chat_id", chatID.String(), "")
	}
	return nil
}

func (s *ChatService) CreateMessage(ctx context.Context, userID uuid.UUID, chatID uuid.UUID, content string, previousID uuid.UUID, preset string) (CreateMessageReturn, error) {

	var accepted acceptedMessage
	err := pgx.BeginFunc(ctx, s.db, func(tx pgx.Tx) error {
		q := New(tx)
		scope, err := q.ChatScope(ctx, ChatScopeParams{ChatID: chatID, UserID: userID})
		bound := err == nil
		if err != nil && !errors.Is(err, pgx.ErrNoRows) {
			return err
		}
		if bound {
			if err := requireStudent(ctx, q, userID); err != nil {
				return err
			}
			exp, err := q.LockChatExperiment(ctx, scope.ExperimentID)
			if err != nil {
				return scopeError(err)
			}
			if !exp.Writable {
				return readOnly
			}
			settings, err := pageSettings(ctx, q, userID, CourseContext(scope))
			if err != nil {
				return err
			}
			if settings.PresetSelection != "SELECTED" || !settings.PresetID.Valid || settings.PresetID.String == "" {
				return presetUnavailable
			}
			preset = settings.PresetID.String
		}
		accepted, err = s.acceptMessage(ctx, q, userID, chatID, content, previousID, preset, bound)
		return err
	})
	if err != nil {
		return CreateMessageReturn{}, err
	}
	id := accepted.result.ReplyMessageID
	stream := s.streamHub.CreateStream(id)
	go s.streamProcessor(context.Background(), chatID, id, stream, accepted.request, accepted.title)
	return accepted.result, nil
}

type acceptedMessage struct {
	result  CreateMessageReturn
	request AgentsRequest
	title   bool
}

func (s *ChatService) acceptMessage(ctx context.Context, q ChatQuerier, userID, chatID uuid.UUID, content string, previousID uuid.UUID, preset string, bound bool) (acceptedMessage, error) {

	chat, err := q.GetChatByUser(ctx, GetChatByUserParams{
		ID:     chatID,
		UserID: userID,
	})
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return acceptedMessage{}, handlerutil.NewNotFoundError("chat", "chat_id", chatID.String(), "")
		}
		return acceptedMessage{}, databaseutil.WrapDBErrorWithKeyValue(err, "chat", "chat_id", chatID.String(), s.logger, "get chat")
	}
	if chat.ID == uuid.Nil {
		return acceptedMessage{}, handlerutil.NewNotFoundError("chat", "chat_id", chatID.String(), "")
	}

	// Create message in DB
	userMessage, err := q.CreateMessage(ctx, CreateMessageParams{
		ChatID: chatID,
		Content: pgtype.Text{
			String: content,
			Valid:  true,
		},
		Role:   string(MessageRoleUser),
		Status: string(MessageStatusDone),
		PreviousID: pgtype.UUID{
			Bytes: [16]byte(previousID),
			Valid: previousID != uuid.Nil,
		},
	})
	if err != nil {
		return acceptedMessage{}, databaseutil.WrapDBError(err, s.logger, "create message")
	}

	allMessages, err := s.messagesFrom(ctx, q, chatID)
	if err != nil {
		return acceptedMessage{}, err
	}
	history := createChatHistory(allMessages)

	// create response message in DB
	llmMessage, err := q.CreateMessage(ctx, CreateMessageParams{
		ChatID: chatID,
		Content: pgtype.Text{
			String: "",
			Valid:  true,
		},
		Role:   string(MessageRoleAssistant),
		Status: string(MessageStatusStreaming),
		PreviousID: pgtype.UUID{
			Bytes: [16]byte(userMessage.ID),
			Valid: true,
		},
	})
	if err != nil {
		return acceptedMessage{}, databaseutil.WrapDBError(err, s.logger, "create response message")
	}

	// update chat
	createTitle := false
	newTitle := chat.Title
	if newTitle == "" {
		newTitle = truncateTitle(content)
		createTitle = true
	}
	if _, err = q.UpdateChat(ctx, UpdateChatParams{
		ID:    chatID,
		Title: newTitle,
	}); err != nil {
		return acceptedMessage{}, databaseutil.WrapDBError(err, s.logger, "update chat title")
	}

	// create provider request
	providerReq := AgentsRequest{
		Messages: history,
		Preset:   preset,
		Session:  chatID.String(),
		Stream:   true,
		User:     userID.String(),
	}

	providerReq.CourseBound = bound

	return acceptedMessage{request: providerReq, title: createTitle, result: CreateMessageReturn{
		Message: MessageReturn{
			ID:         userMessage.ID,
			Content:    userMessage.Content.String,
			Role:       MessageRole(userMessage.Role),
			Status:     MessageStatus(userMessage.Status),
			CreatedAt:  userMessage.CreatedAt.Time,
			PreviousID: previousID, //!
		},
		ReplyMessageID: llmMessage.ID,
	}}, nil

}

func (s *ChatService) Stream(ctx context.Context, userID uuid.UUID, messageID uuid.UUID) (bool, <-chan StreamChunk, <-chan error, func()) {
	msg, err := s.querier.GetMessageByUser(ctx, GetMessageByUserParams{
		ID:     messageID,
		UserID: userID,
	})
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return false, nil, nil, func() {}
		}
		return true, nil, errorStream(databaseutil.WrapDBErrorWithKeyValue(err, "message", "message_id", messageID.String(), s.logger, "get stream message")), func() {}
	}

	if msg.Role != string(MessageRoleAssistant) {
		return false, nil, nil, func() {}
	}
	streamEvent, ok := s.streamHub.GetStream(messageID)
	if ok {
		llmCh, errCh, cancel := streamEvent.Subscribe()
		return ok, llmCh, errCh, cancel
	}

	switch MessageStatus(msg.Status) {
	case MessageStatusDone:
		if len(msg.AgenticData) > 0 {
			var data AgenticData
			if err := json.Unmarshal(msg.AgenticData, &data); err != nil {
				return true, nil, errorStream(fmt.Errorf("decode message agentic data: %w", err)), func() {}
			}
			return true, completedAgenticStream(data), closedErrorStream(), func() {}
		}
		return true, completedStream(msg.Content.String), closedErrorStream(), func() {}
	case MessageStatusError:
		if msg.ErrorCode.Valid && msg.ErrorCode.String != "stream_error" {
			return true, nil, errorStream(courseError(msg.ErrorCode.String)), func() {}
		}
		return true, nil, errorStream(fmt.Errorf("message stream failed")), func() {}
	default:
		return true, nil, errorStream(fmt.Errorf("message stream is unavailable")), func() {}
	}
}

func (s *ChatService) streamProcessor(ctx context.Context, chatID uuid.UUID, messageID uuid.UUID, streamEvent *StreamEvent, providerReq AgentsRequest, createTitle bool) {
	llmCh, errCh := s.provider.Stream(ctx, providerReq)
	var replyCode string
	endFlag := false
	for !endFlag && (llmCh != nil || errCh != nil) {
		select {
		case <-ctx.Done():
			streamEvent.Fail(ctx.Err())
			endFlag = true
		case err, ok := <-errCh:
			if !ok {
				errCh = nil
				continue
			}
			if err != nil {
				streamEvent.Fail(err)
				endFlag = true
			}
		case chunk, ok := <-llmCh:
			if !ok {
				llmCh = nil
				continue
			}
			if chunk.Agentic != nil && chunk.Agentic.Type == AgentEventError {
				if chunk.Agentic.Code == "" {
					chunk.Agentic.Code = "stream_error"
				}
				replyCode = chunk.Agentic.Code
			}
			if err := streamEvent.Apply(chunk); err != nil {
				streamEvent.Fail(err)
				endFlag = true
				continue
			}
			endFlag = chunk.Terminal()
		}
	}

	if !endFlag {
		streamEvent.Fail(fmt.Errorf("upstream stream ended before finish"))
	}

	status, fullChunk, agenticData, agentic, err := streamEvent.Get()
	if err != nil {
		replyCode = streamCode(err)
		SSEError(err, s.logger)
	}
	// Use a fresh context so client disconnect doesn't prevent persisting the final state.
	updateCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	var encodedAgenticData []byte
	if agentic {
		encodedAgenticData, err = json.Marshal(agenticData)
		if err != nil {
			SSEError(fmt.Errorf("encode message agentic data: %w", err), s.logger)
			status = MessageStatusError
		}
	}
	_, err = s.querier.UpdateMessage(updateCtx, UpdateMessageParams{
		ID: messageID,
		Content: pgtype.Text{
			String: fullChunk,
			Valid:  true,
		},
		Status:      string(status),
		ErrorCode:   pgtype.Text{String: replyCode, Valid: status == MessageStatusError && replyCode != ""},
		AgenticData: encodedAgenticData,
	})
	if err != nil {
		SSEError(err, s.logger)
	}
	s.streamHub.DeleteStream(messageID)
	if err != nil {
		return
	}

	// title generate
	if status == MessageStatusDone && createTitle {
		title, err := s.createTitleByLLM(updateCtx, chatID)
		if err != nil {
			SSEError(err, s.logger)
			return
		}
		_, err = s.querier.UpdateChat(updateCtx, UpdateChatParams{
			ID:    chatID,
			Title: truncateTitle(title),
		})
		if err != nil {
			SSEError(err, s.logger)
			return
		}
	}

}

func truncateTitle(title string) string {
	const maxTitleRunes = 255

	runes := []rune(title)
	if len(runes) <= maxTitleRunes {
		return title
	}
	return string(runes[:maxTitleRunes])
}

func (s *ChatService) ValidatePreviousID(ctx context.Context, userID uuid.UUID, previousID uuid.UUID, chatID uuid.UUID) error {
	if previousID == uuid.Nil {
		return nil
	}
	msg, err := s.querier.GetMessageByUser(ctx, GetMessageByUserParams{
		ID:     previousID,
		UserID: userID,
	})
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return handlerutil.NewNotFoundError("message", "previous_id", previousID.String(), "")
		}
		return databaseutil.WrapDBErrorWithKeyValue(err, "message", "ID", previousID.String(), s.logger, "validate previous id")
	}
	if msg.ID == uuid.Nil {
		return handlerutil.NewNotFoundError("message", "previous_id", previousID.String(), "")
	}
	if msg.ChatID != chatID {
		return handlerutil.NewNotFoundError("message", "previous_id", previousID.String(), fmt.Sprintf("previous message does not belong to the same chat: previous_id=%s, chat_id=%s", previousID.String(), chatID.String()))
	}
	return nil
}

func (s *ChatService) createTitleByLLM(ctx context.Context, chatID uuid.UUID) (string, error) {
	messages, err := s.fetchMessages(ctx, chatID)
	if err != nil {
		return "", err
	}
	history := createChatHistory(messages)
	title, err := s.provider.GetTitle(ctx, history)
	if err != nil {
		return "", databaseutil.WrapDBErrorWithKeyValue(err, "title", "chat_id", chatID.String(), s.logger, "get title for chat")
	}
	return title, nil
}

func createChatHistory(allMessages []MessageReturn) []ChatMessage {
	if len(allMessages) == 0 {
		return nil
	}

	allMessagesMap := make(map[uuid.UUID]MessageReturn, len(allMessages))
	for _, msg := range allMessages {
		allMessagesMap[msg.ID] = msg
	}

	history := make([]ChatMessage, 0, len(allMessages))
	idNow := allMessages[len(allMessages)-1].ID

	for {
		msg, ok := allMessagesMap[idNow]
		if !ok {
			break
		}
		history = append(history, ChatMessage{
			Role:    msg.Role,
			Content: msg.Content,
		})
		if msg.PreviousID == uuid.Nil {
			break
		}
		idNow = msg.PreviousID
	}

	result := make([]ChatMessage, 0, len(history))
	for i := len(history) - 1; i >= 0; i-- {
		result = append(result, history[i])
	}

	return result
}

func SSEError(err error, logger *zap.Logger) {
	logger.Warn("Handling SSE Error", zap.String("problem", "SSE Error"), zap.Error(err))
}

func completedStream(content string) <-chan StreamChunk {
	runes := []rune(content)
	ch := make(chan StreamChunk, len(runes)+1)
	for _, r := range runes {
		ch <- StreamChunk{Legacy: &StreamDelta{Delta: string(r)}}
	}
	ch <- StreamChunk{Legacy: &StreamDelta{IsFinished: true}}
	close(ch)
	return ch
}

func completedAgenticStream(data AgenticData) <-chan StreamChunk {
	chunks := make([]StreamChunk, 0, len(data.Parts)*3+4)
	if len(data.Cast) > 0 {
		chunks = append(chunks, agentChunk(AgentEvent{Type: AgentEventCast, Characters: data.Cast}))
	}

	if len(data.ReplayEvents) > 0 {
		chunks = appendRecordedSnapshot(chunks, data)
	} else if len(data.AgentRuns) > 0 {
		chunks = appendAgentRunSnapshot(chunks, data)
	} else {
		chunks = appendLegacyPartSnapshot(chunks, data.Parts)
	}
	chunks = append(chunks, agentChunk(AgentEvent{
		Type:         AgentEventDone,
		FinishReason: data.FinishReason,
		Status:       MessageStatusDone,
	}))

	ch := make(chan StreamChunk, len(chunks))
	for _, chunk := range chunks {
		ch <- chunk
	}
	close(ch)
	return ch
}

func appendRecordedSnapshot(chunks []StreamChunk, data AgenticData) []StreamChunk {
	runs := make(map[string]AgentRun, len(data.AgentRuns))
	for _, run := range data.AgentRuns {
		runs[run.ID] = run
	}
	indices := make(map[string]int32, len(data.Parts))
	for i, part := range data.Parts {
		indices[part.ID] = int32(i)
	}
	for _, recorded := range data.ReplayEvents {
		event := AgentEvent{Type: recorded.Type}
		switch recorded.Type {
		case AgentEventAgentStart, AgentEventAgentEnd:
			run := runs[recorded.AgentRunID]
			event.Agent = run.Agent
			if recorded.Type == AgentEventAgentStart {
				event.Parent = runs[run.ParentRunID].Agent
				event.SummonedBy = run.SummonedBy
			}
		case AgentEventPartStart, AgentEventPartEnd:
			index := indices[recorded.PartID]
			part := data.Parts[index]
			if recorded.Type == AgentEventPartStart {
				part = partStartSnapshot(part)
			}
			event.Index, event.Part = &index, &part
		}
		chunks = append(chunks, agentChunk(event))
	}
	return chunks
}

// appendAgentRunSnapshot replays persisted invocations rather than treating
// consecutive parts from the same character as a single run.
func appendAgentRunSnapshot(chunks []StreamChunk, data AgenticData) []StreamChunk {
	runIndices := make(map[string]int, len(data.AgentRuns))
	for i, run := range data.AgentRuns {
		runIndices[run.ID] = i
	}
	var active []AgentRun
	closeRun := func() {
		run := active[len(active)-1]
		chunks = append(chunks, agentChunk(AgentEvent{Type: AgentEventAgentEnd, Agent: run.Agent}))
		active = active[:len(active)-1]
	}
	startRun := func(run AgentRun) {
		for len(active) > 0 && active[len(active)-1].ID != run.ParentRunID {
			closeRun()
		}
		var parent string
		if i, ok := runIndices[run.ParentRunID]; ok {
			parent = data.AgentRuns[i].Agent
		}
		chunks = append(chunks, agentChunk(AgentEvent{
			Type:       AgentEventAgentStart,
			Agent:      run.Agent,
			Parent:     parent,
			SummonedBy: run.SummonedBy,
		}))
		active = append(active, run)
	}

	nextRun := 0
	for i, part := range data.Parts {
		if target, ok := runIndices[part.AgentRunID]; ok {
			for nextRun <= target {
				startRun(data.AgentRuns[nextRun])
				nextRun++
			}
			for len(active) > 0 && active[len(active)-1].ID != part.AgentRunID {
				closeRun()
			}
		}
		chunks = appendPartSnapshot(chunks, int32(i), part)
	}
	for nextRun < len(data.AgentRuns) {
		startRun(data.AgentRuns[nextRun])
		nextRun++
	}
	for len(active) > 0 {
		closeRun()
	}
	return chunks
}

// Older snapshots do not contain invocation IDs. Keep their existing replay
// behavior without inventing run IDs that would change on each reload.
func appendLegacyPartSnapshot(chunks []StreamChunk, parts []MessagePart) []StreamChunk {
	var activeAgent string
	for i, part := range parts {
		if part.Agent != activeAgent {
			if activeAgent != "" {
				chunks = append(chunks, agentChunk(AgentEvent{Type: AgentEventAgentEnd, Agent: activeAgent}))
			}
			activeAgent = part.Agent
			chunks = append(chunks, agentChunk(AgentEvent{Type: AgentEventAgentStart, Agent: activeAgent}))
		}
		chunks = appendPartSnapshot(chunks, int32(i), part)
	}
	if activeAgent != "" {
		chunks = append(chunks, agentChunk(AgentEvent{Type: AgentEventAgentEnd, Agent: activeAgent}))
	}
	return chunks
}

func appendPartSnapshot(chunks []StreamChunk, index int32, part MessagePart) []StreamChunk {
	startPart := partStartSnapshot(part)
	return append(chunks,
		agentChunk(AgentEvent{Type: AgentEventPartStart, Index: &index, Part: &startPart}),
		agentChunk(AgentEvent{Type: AgentEventPartEnd, Index: &index, Part: &part}),
	)
}

func partStartSnapshot(part MessagePart) MessagePart {
	part.Text = ""
	part.Arguments = nil
	part.Status = ""
	part.Content = nil
	return part
}

func agentChunk(event AgentEvent) StreamChunk {
	return StreamChunk{Agentic: &event}
}

func errorStream(err error) <-chan error {
	ch := make(chan error, 1)
	ch <- err
	close(ch)
	return ch
}

// mmm
func closedErrorStream() <-chan error {
	ch := make(chan error)
	close(ch)
	return ch
}
