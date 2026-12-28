package experiment

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"

	databaseutil "github.com/NYCU-SDC/summer/pkg/database"
	handlerutil "github.com/NYCU-SDC/summer/pkg/handler"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

type PresetState struct {
	Selection    string  `json:"selection"`
	ID           *string `json:"presetId"`
	Availability *string `json:"availability"`
}

func storedPreset(selection string, id *string) *PresetState {
	p := &PresetState{Selection: selection}
	if selection == "SELECTED" {
		unknown := "UNKNOWN"
		p.Availability = &unknown
		p.ID = id
	}
	return p
}

type Replacement struct{ Actor, Experiment, Original, Target, Key uuid.UUID }
type assignmentConflict struct{ kind, detail string }

func (e assignmentConflict) Error() string { return e.detail }
func (e assignmentConflict) Unwrap() error { return errExperimentConflict }
func assignmentError(detail string) error  { return assignmentConflict{"ASSIGNMENT_CONFLICT", detail} }
func validateCourseMutation(e Record) error {
	if e.CoursesFrozen || (e.Status != StatusScheduled && e.Status != StatusDraft) {
		return assignmentError("experiment course assignments are frozen")
	}
	return nil
}

func (s *Service) ReplaceCourse(ctx context.Context, r Replacement) (CourseAssignment, error) {
	var result CourseAssignment
	hash := sha256.Sum256(r.Target[:])
	scope := ReplacementReplayParams{ActorID: r.Actor, ExperimentID: r.Experiment, OriginalCourseID: r.Original, IdempotencyKey: r.Key}
	// Avoid contacting the catalog on retries. A concurrent commit between
	// this read and the transaction is handled by the second lookup under lock.
	replay, err := s.repo.ReplacementReplay(ctx, scope)
	if err == nil {
		err = decodeReplacement(replay, hash, &result)
		return result, err
	}
	if !errors.Is(err, pgx.ErrNoRows) {
		return result, databaseutil.WrapDBError(err, s.logger, "read replacement replay")
	}
	var ids map[string]bool
	if s.presetIDs != nil {
		if catalog, lookupErr := s.presetIDs(ctx); lookupErr == nil {
			ids = catalog
		}
	}
	err = s.repo.WithinTx(ctx, func(repo MutationRepository) error {
		locked, err := repo.TryReplacementLock(ctx, r.Actor.String()+"/"+r.Experiment.String()+"/"+r.Original.String()+"/"+r.Key.String())
		if err != nil {
			return err
		}
		if !locked {
			return assignmentConflict{"REQUEST_IN_PROGRESS", "replacement is in progress"}
		}
		replay, err := repo.ReplacementReplay(ctx, scope)
		if err == nil {
			return decodeReplacement(replay, hash, &result)
		}
		if !errors.Is(err, pgx.ErrNoRows) {
			return err
		}
		exp, err := repo.LockByID(ctx, r.Experiment)
		if err != nil {
			return err
		}
		if exp.CoursesFrozen || exp.Status != StatusScheduled {
			return assignmentError("replacement requires an unstarted scheduled experiment")
		}
		if r.Original == r.Target {
			return assignmentError("replacement course is already assigned")
		}
		courses, err := repo.LockCourseCandidates(ctx, []uuid.UUID{r.Original, r.Target})
		if err != nil {
			return err
		}
		if len(courses) != 2 {
			return pgx.ErrNoRows
		}
		for _, c := range courses {
			if c.ID == r.Target && c.Status != CourseStatusPUBLISHED {
				return assignmentError("replacement course must be published")
			}
		}
		if err := repo.RemoveCourse(ctx, r.Experiment, r.Original); err != nil {
			return err
		}
		added, err := repo.AddCourses(ctx, r.Experiment, []uuid.UUID{r.Target})
		if err != nil {
			if errors.Is(databaseutil.WrapDBError(err, s.logger, "replace course"), databaseutil.ErrUniqueViolation) {
				return assignmentError("replacement course is already assigned")
			}
			return err
		}
		result = added[0]
		applyAvailability(result.Course.Preset, ids)
		body, err := json.Marshal(result)
		if err != nil {
			return err
		}
		return repo.SaveReplacement(ctx, SaveReplacementParams{ActorID: r.Actor, ExperimentID: r.Experiment, OriginalCourseID: r.Original, IdempotencyKey: r.Key, RequestHash: hash[:], ResponseBody: body})
	})
	if errors.Is(err, pgx.ErrNoRows) {
		return CourseAssignment{}, handlerutil.NewNotFoundError("course assignment", "courseId", r.Original.String(), "")
	}
	if err != nil && !errors.Is(err, errExperimentConflict) {
		err = databaseutil.WrapDBError(err, s.logger, "replace experiment course")
	}
	return result, err
}

func (s *Service) WithPresetCatalog(lookup func(context.Context) (map[string]bool, error)) *Service {
	s.presetIDs = lookup
	return s
}

func (s *Service) resolveAvailability(ctx context.Context, items []CourseAssignment) {
	if s.presetIDs == nil {
		return
	}
	var ids map[string]bool
	for _, assignment := range items {
		p := assignment.Course.Preset
		if p == nil || p.Selection != "SELECTED" || p.ID == nil {
			continue
		}
		if ids == nil {
			var err error
			ids, err = s.presetIDs(ctx)
			if err != nil {
				return
			}
		}
		applyAvailability(p, ids)
	}
}

func applyAvailability(p *PresetState, ids map[string]bool) {
	if p == nil || p.ID == nil || ids == nil {
		return
	}
	availability := "REMOVED"
	if ids[*p.ID] {
		availability = "AVAILABLE"
	}
	p.Availability = &availability
}

func decodeReplacement(replay ReplacementReplayRow, hash [sha256.Size]byte, result *CourseAssignment) error {
	if !bytes.Equal(hash[:], replay.RequestHash) {
		return assignmentConflict{"IDEMPOTENCY_KEY_REUSED", "key already used for a different replacement"}
	}
	return json.Unmarshal(replay.ResponseBody, result)
}
