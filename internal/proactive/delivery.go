// SPDX-License-Identifier: AGPL-3.0-or-later

package proactive

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
)

var ErrDraftUnavailable = errors.New("proactive: draft or destination unavailable")

// ResolveDraft is shared by the conversation tool and web inbox. Stage files
// alongside their destination before competing for the pending decision.
// Never overwrite an existing delivery, including after an uncertain commit.
func (s *LoopStore) ResolveDraft(ctx context.Context, id, status, specRoot, workRoot string) (string, []string, error) {
	card, err := s.GetCard(ctx, id)
	if err != nil {
		return "", nil, err
	}
	if card.Status != "pending" {
		return "", nil, ErrCardAlreadyResolved
	}
	if status != "accepted" || card.ArtifactPath == "" {
		return "", nil, s.ResolveCard(ctx, id, status)
	}

	src := filepath.Clean(card.ArtifactPath)
	if strings.TrimSpace(workRoot) == "" || !isConfinedSpeculativeSubdir(src, specRoot) {
		return "", nil, ErrDraftUnavailable
	}
	if err := os.MkdirAll(workRoot, 0700); err != nil {
		return "", nil, err
	}
	parent := filepath.Join(workRoot, "deliverables")
	if err := os.Mkdir(parent, 0700); err != nil && !errors.Is(err, os.ErrExist) {
		return "", nil, err
	}
	if !isConfinedSpeculativeSubdir(parent, workRoot) {
		return "", nil, ErrDraftUnavailable
	}
	stage, err := os.MkdirTemp(parent, ".draft-")
	if err != nil {
		return "", nil, err
	}
	defer os.RemoveAll(stage)
	files, err := copyDraftFiles(ctx, src, stage)
	if err != nil {
		return "", nil, err
	}
	if len(files) == 0 {
		return "", nil, ErrDraftUnavailable
	}
	dest := filepath.Join(parent, filepath.Base(src))
	err = s.resolveWithDelivery(ctx, id, status, func() error {
		if _, err := os.Lstat(dest); !errors.Is(err, os.ErrNotExist) {
			return ErrDraftUnavailable
		}
		return os.Rename(stage, dest)
	})
	if err != nil {
		return "", nil, err
	}
	return dest, files, nil
}

func copyDraftFiles(ctx context.Context, src, stage string) ([]string, error) {
	entries, err := os.ReadDir(src)
	if err != nil {
		return nil, err
	}
	dir, err := os.OpenRoot(src)
	if err != nil {
		return nil, err
	}
	defer dir.Close()
	var files []string
	for _, entry := range entries {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		info, err := entry.Info()
		if err != nil {
			return nil, err
		}
		if !info.Mode().IsRegular() {
			continue
		}
		data, err := dir.ReadFile(entry.Name())
		if err != nil {
			return nil, err
		}
		if err := os.WriteFile(filepath.Join(stage, entry.Name()), data, 0600); err != nil {
			return nil, err
		}
		files = append(files, entry.Name())
	}
	return files, nil
}
