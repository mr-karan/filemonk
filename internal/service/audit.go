package service

import (
	"context"
	"log/slog"
	"net/http"
	"sync"
	"sync/atomic"
	"time"

	"github.com/google/uuid"
	"github.com/mr-karan/filemonk/internal/metrics"
	"github.com/mr-karan/filemonk/internal/middleware"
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
	Action       string
	ResourceType string
	ResourceID   uuid.UUID
	ProjectID    uuid.UUID
	// ProjectLabel names the project as it was at the time, so the record
	// survives the project being deleted.
	ProjectLabel string
	Metadata     model.JSONB
}

// fillFromContext defaults the durable labels from the request context, so
// every call site gets a record that stays readable after the project or
// account it names is deleted — without each handler remembering to.
func (e *AuditEntry) fillFromContext(ctx context.Context) {
	if e.ProjectLabel == "" {
		if p := middleware.GetProjectFromContext(ctx); p != nil {
			e.ProjectLabel = p.Name
			if e.ProjectID == uuid.Nil {
				e.ProjectID = p.ID
			}
		}
	}

	if e.ActorLabel == "" {
		if u := middleware.GetUserFromContext(ctx); u != nil {
			e.ActorLabel = u.Email
			if e.UserID == nil {
				id := u.ID
				e.UserID = &id
			}
		}
	}
}

// toLog converts an entry for persistence, mapping zero UUIDs to nulls.
func (e *AuditEntry) toLog(ip, userAgent string) *model.AuditLog {
	log := &model.AuditLog{
		UserID:       e.UserID,
		ActorLabel:   e.ActorLabel,
		Action:       e.Action,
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
}

const (
	auditBatchSize   = 64
	auditEnqueueWait = 100 * time.Millisecond
)

func NewAuditService(auditRepo *repository.AuditRepository, logger *slog.Logger) *AuditService {
	return &AuditService{
		auditRepo: auditRepo,
		logger:    logger.With("component", "audit_service"),
		buffer:    make(chan *auditLog, 10000),
		done:      make(chan struct{}),
	}
}

func (s *AuditService) Start(ctx context.Context) {
	s.wg.Add(1)
	go s.processLoop(ctx)
	s.logger.Info("audit service started")
}

func (s *AuditService) Stop() {
	close(s.done)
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
			}
		}
	}
}

// Log queues an entry for asynchronous persistence. It returns nothing:
// failures to persist are already logged, counted in metrics.AuditLogsDropped
// and dropped visibly, so a caller had nothing useful to do with an error.
func (s *AuditService) Log(ctx context.Context, entry *AuditEntry) {
	entry.fillFromContext(ctx)
	log := entry.toLog(middleware.ClientIPFromContext(ctx), middleware.UserAgentFromContext(ctx))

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

// LogWithRequest is Log for handlers that hold the request rather than the
// context. RequestInfo runs router-wide, so the request's context carries
// everything Log needs.
func (s *AuditService) LogWithRequest(r *http.Request, entry *AuditEntry) {
	s.Log(r.Context(), entry)
}
