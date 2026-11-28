package service

import (
	"context"
	"sync"
	"time"

	"github.com/mr-karan/filemonk/internal/repository"
)

const auditLabelTTL = time.Minute

type AuditLabelCache struct {
	repo     *repository.AuditRepository
	mu       sync.Mutex
	loadedAt time.Time
	actors   []string
	projects []string
}

func NewAuditLabelCache(repo *repository.AuditRepository) *AuditLabelCache {
	return &AuditLabelCache{repo: repo}
}

func (c *AuditLabelCache) DistinctLabels(ctx context.Context) (actors, projects []string, err error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if time.Since(c.loadedAt) < auditLabelTTL {
		return c.actors, c.projects, nil
	}
	actors, projects, err = c.repo.DistinctLabels(ctx)
	if err != nil {
		return nil, nil, err
	}
	c.actors, c.projects, c.loadedAt = actors, projects, time.Now()
	return actors, projects, nil
}
