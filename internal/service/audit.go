package service

import (
	"context"
	"log/slog"
	"sync"
	"sync/atomic"
	"time"

	"github.com/google/uuid"

	"github.com/mr-karan/filemonk/internal/metrics"
	"github.com/mr-karan/filemonk/internal/model"
	"github.com/mr-karan/filemonk/internal/repository"
)

// AuditEntry describes one action to record. Zero-valued ProjectID and
// ResourceID mean "not applicable" — an instance-scoped event such as a
// settings change has neither.
type AuditEntry struct {
	UserID *uuid.UUID
	// ActorLabel names who acted, captured now so the record stays readable
	// after the account is deleted.
	ActorLabel   string
	Action       model.AuditAction
	ResourceType string
	ResourceID   uuid.UUID
	ProjectID    uuid.UUID
	// ProjectLabel names the project as it was at the time, so the record
	// survives the project being deleted.
	ProjectLabel string
	Metadata     model.JSONB
}

func (e *AuditEntry) fillFromRequest(facts model.RequestFacts) {
	if e.ProjectLabel == "" {
		e.ProjectLabel = facts.ProjectLabel
		if e.ProjectID == uuid.Nil {
			e.ProjectID = facts.ProjectID
		}
	}
	if e.ActorLabel == "" {
		e.ActorLabel = facts.ActorLabel
		if e.UserID == nil {
			e.UserID = facts.UserID
		}
	}
}

func (e *AuditEntry) toLog(ip, userAgent string) *model.AuditLog {
	log := &model.AuditLog{
		UserID:       e.UserID,
		ActorLabel:   e.ActorLabel,
		Action:       string(e.Action),
		ResourceType: e.ResourceType,
		ProjectLabel: e.ProjectLabel,
		IPAddress:    ip,
		UserAgent:    userAgent,
		Metadata:     e.Metadata,
	}

	if e.ProjectID != uuid.Nil {
		id := e.ProjectID
		log.ProjectID = &id
	}
	if e.ResourceID != uuid.Nil {
		id := e.ResourceID
		log.ResourceID = &id
	}

	return log
}

type auditLog struct {
	log *model.AuditLog
}

type AuditService struct {
	auditRepo    *repository.AuditRepository
	logger       *slog.Logger
	buffer       chan *auditLog
	wg           sync.WaitGroup
	done         chan struct{}
	droppedCount atomic.Int64
	failedCount  atomic.Int64
	stopOnce     sync.Once
}

// Lost returns how many entries this server could not save since it started.
func (s *AuditService) Lost() int64 { return s.droppedCount.Load() + s.failedCount.Load() }

const (
	auditBatchSize   = 64
	auditEnqueueWait = 100 * time.Millisecond
)

func NewAuditService(auditRepo *repository.AuditRepository, logger *slog.Logger) *AuditService {
	s := &AuditService{
		auditRepo: auditRepo,
		logger:    logger.With("component", "audit_service"),
		buffer:    make(chan *auditLog, 10000),
		done:      make(chan struct{}),
	}
	s.wg.Add(1)
	go s.processLoop(context.Background())
	s.logger.Info("audit service started")
	return s
}

func (s *AuditService) Stop() {
	s.stopOnce.Do(func() { close(s.done) })
	s.wg.Wait()
	dropped := s.droppedCount.Load()
	if dropped > 0 {
		s.logger.Warn("audit service stopped", "total_dropped", dropped)
	} else {
		s.logger.Info("audit service stopped")
	}
}

func (s *AuditService) processLoop(ctx context.Context) {
	defer s.wg.Done()

	for {
		select {
		case <-s.done:
			s.drain(ctx)
			return
		case entry := <-s.buffer:
			s.writeBatch(ctx, s.collectBatch(entry))
		}
	}
}

func (s *AuditService) drain(ctx context.Context) {
	for {
		select {
		case entry := <-s.buffer:
			s.writeBatch(ctx, s.collectBatch(entry))
		default:
			metrics.AuditQueueDepth.Set(float64(len(s.buffer)))
			return
		}
	}
}

func (s *AuditService) collectBatch(first *auditLog) []*model.AuditLog {
	batch := make([]*model.AuditLog, 0, auditBatchSize)
	batch = append(batch, first.log)

collect:
	for len(batch) < auditBatchSize {
		select {
		case entry := <-s.buffer:
			batch = append(batch, entry.log)
		default:
			break collect
		}
	}
	return batch
}

func (s *AuditService) writeBatch(ctx context.Context, entries []*model.AuditLog) {
	metrics.AuditQueueDepth.Set(float64(len(s.buffer)))
	if err := s.auditRepo.CreateBatch(ctx, entries); err != nil {
		s.logger.Warn("audit batch failed, retrying entries individually",
			"count", len(entries),
			"error", err,
		)
		for _, entry := range entries {
			if err := s.auditRepo.Create(ctx, entry); err != nil {
				s.logger.Error("failed to write audit log",
					"action", entry.Action,
					"error", err,
				)
				metrics.AuditLogWriteErrors.Inc()
				s.failedCount.Add(1)
			}
		}
	}
}

// NewAuditLog combines an entry with the request it came from. Queued events
// and events written with their change are both built here.
func NewAuditLog(facts model.RequestFacts, entry AuditEntry) *model.AuditLog {
	entry.fillFromRequest(facts)
	if facts.TokenID != uuid.Nil || facts.ConnectionID != uuid.Nil || facts.Via != "" || (facts.ActorName != "" && entry.UserID != nil) {
		if entry.Metadata == nil {
			entry.Metadata = make(model.JSONB)
		}
		if facts.TokenID != uuid.Nil {
			key := "token_id"
			// The event is about a token, so the key already names that one.
			if _, exists := entry.Metadata[key]; exists {
				key = "actor_token_id"
			}
			entry.Metadata[key] = facts.TokenID
		}
		if facts.ConnectionID != uuid.Nil {
			entry.Metadata["connection_id"] = facts.ConnectionID
		}
		if _, exists := entry.Metadata["via"]; !exists && facts.Via != "" {
			entry.Metadata["via"] = facts.Via
		}
		if facts.Client != "" {
			entry.Metadata["client"] = facts.Client
		}
		if facts.ActorName != "" && entry.UserID != nil && facts.UserID != nil && *entry.UserID == *facts.UserID {
			entry.Metadata["actor_name"] = facts.ActorName
		}
	}
	return entry.toLog(facts.IPAddress, facts.UserAgent)
}

// Log queues an entry for asynchronous persistence. It returns nothing:
// failures to persist are already logged, counted in metrics.AuditLogsDropped
// and dropped visibly, so a caller had nothing useful to do with an error.
func (s *AuditService) Log(facts model.RequestFacts, entry AuditEntry) {
	log := NewAuditLog(facts, entry)

	select {
	case s.buffer <- &auditLog{log: log}:
		metrics.AuditLogsTotal.Inc()
		metrics.AuditQueueDepth.Set(float64(len(s.buffer)))
	default:
		metrics.AuditQueueDepth.Set(float64(len(s.buffer)))
		s.logger.Warn("audit buffer full, waiting briefly to preserve log",
			"action", entry.Action,
			"buffer_depth", len(s.buffer),
		)
		timer := time.NewTimer(auditEnqueueWait)
		defer timer.Stop()
		select {
		case s.buffer <- &auditLog{log: log}:
			metrics.AuditLogsTotal.Inc()
			metrics.AuditQueueDepth.Set(float64(len(s.buffer)))
		case <-timer.C:
			dropped := s.droppedCount.Add(1)
			metrics.AuditLogsDropped.Inc()
			s.logger.Error("audit log dropped after buffer wait timeout",
				"action", entry.Action,
				"total_dropped", dropped,
			)
		}
	}
}
