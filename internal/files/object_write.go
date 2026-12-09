package files

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"time"

	"github.com/mr-karan/filemonk/internal/model"
	"github.com/mr-karan/filemonk/internal/repository"
)

func (o *Operations) writeObject(ctx context.Context, project *model.Project, file *model.File, body io.Reader, sourceKey string, reservation repository.WriteQuotaReservation, publish func(context.Context) error) error {
	deletions := o.deps.Deletions
	backend := o.deps.Storage.GetBackendForProject(project)
	reserve := func(ctx context.Context) error {
		return deletions.ReserveWrite(ctx, project, file, reservation)
	}
	write := func(ctx context.Context) error {
		if body == nil {
			if err := backend.Copy(ctx, sourceKey, file.StorageKey); err != nil {
				return fmt.Errorf("copying object: %w", err)
			}
			return nil
		}
		hasher := sha256.New()
		if err := backend.Put(ctx, file.StorageKey, io.TeeReader(body, hasher), file.SizeBytes, file.MimeType); err != nil {
			return fmt.Errorf("storing object: %w", err)
		}
		file.ChecksumSHA256 = hex.EncodeToString(hasher.Sum(nil))
		return nil
	}
	err := writeAndPublishObject(ctx, deletions, project.StorageBackend, file.StorageKey, reserve, write, publish)
	if err != nil {
		if releaseErr := deletions.ReleaseWrite(ctx, project.StorageBackend, file.StorageKey); releaseErr != nil {
			return errors.Join(err, fmt.Errorf("releasing object quota reservation: %w", releaseErr))
		}
	}
	return err
}

// publish must claim the queued object in the transaction that references it.
// Every other outcome leaves the queue entry for the object reaper.
func writeAndPublishObject(ctx context.Context, deletions *repository.ObjectDeletionRepository, kind model.StorageBackend, key string, reserve, write, publish func(context.Context) error) error {
	grace, err := deletions.Grace(ctx)
	if err != nil {
		return err
	}
	if err := reserve(ctx); err != nil {
		return err
	}

	ctx, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)
	// A transfer may wait on the client or the backend without reading from
	// the body, so refresh independently of reads.
	stop := make(chan struct{})
	stopped := make(chan struct{})
	go func() {
		defer close(stopped)
		ticker := time.NewTicker(grace / 4)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-stop:
				return
			case <-ticker.C:
				if err := deletions.Extend(ctx, kind, key); err != nil {
					cancel(err)
					return
				}
			}
		}
	}()

	writeErr := write(ctx)
	if writeErr != nil {
		cancel(nil)
	}
	// Publication claims the queue row. A refresh that races with the claim
	// could mistake a committed publication for a lost lease.
	close(stop)
	<-stopped
	if writeErr != nil {
		return writeErr
	}
	if err := context.Cause(ctx); err != nil {
		return fmt.Errorf("object write interrupted: %w", err)
	}
	return publish(ctx)
}
