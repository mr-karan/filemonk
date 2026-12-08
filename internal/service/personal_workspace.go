package service

import (
	"context"

	"github.com/mr-karan/filemonk/internal/model"
	"github.com/mr-karan/filemonk/internal/repository"
	"github.com/mr-karan/filemonk/internal/storage"
)

type PersonalWorkspaceService struct {
	projects *repository.ProjectRepository
	settings *SettingsService
	storage  *storage.Manager
}

func NewPersonalWorkspaceService(projects *repository.ProjectRepository, settings *SettingsService, storage *storage.Manager) *PersonalWorkspaceService {
	return &PersonalWorkspaceService{projects: projects, settings: settings, storage: storage}
}

func (s *PersonalWorkspaceService) ShowNavigation(user *model.User) bool {
	return s != nil && user != nil && !user.IsServiceAccount && s.settings.Get().PersonalWorkspacesEnabled
}

func (s *PersonalWorkspaceService) Open(ctx context.Context, user *model.User, facts model.RequestFacts) (*model.Project, error) {
	if user == nil || user.IsServiceAccount || user.DeactivatedAt != nil {
		return nil, nil
	}
	return s.projects.PersonalWorkspace(ctx, user.ID, s.ShowNavigation(user), s.storage.DefaultBackendName(), facts)
}
