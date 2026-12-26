// SPDX-License-Identifier: AGPL-3.0-or-later

package agents

import (
	"context"
	"errors"
	"os/exec"
	"regexp"
	"strings"
)

// Serialize global npm mutations. After waiting, always check PATH again:
// another confirmed request may already have installed this exact binary.
var npmInstallLock = make(chan struct{}, 1)

// Install runs a registry-approved package-manager install without a shell.
// Only npm global installs are currently supported. Script-pipe installers
// stay visible as guidance and require their documented manual flow.
func Install(ctx context.Context, k Known) error {
	registered, ok := ByName(k.Name)
	if !ok || registered.InstallHint != k.InstallHint {
		return errors.New("installer is not registered for this agent")
	}
	args, err := installArgs(registered)
	if err != nil {
		return err
	}
	select {
	case npmInstallLock <- struct{}{}:
		defer func() { <-npmInstallLock }()
	case <-ctx.Done():
		return ctx.Err()
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	for _, bin := range registered.Binaries {
		if _, err := exec.LookPath(bin); err == nil {
			return nil
		}
	}
	path, err := exec.LookPath("npm")
	if err != nil {
		return errors.New("npm was not found on PATH")
	}
	cmd := exec.CommandContext(ctx, path, args...)
	if err := cmd.Run(); err != nil {
		return err
	}
	return nil
}

var npmPackageName = regexp.MustCompile(`^@[a-z0-9._-]+/[a-z0-9._-]+$|^[a-z0-9._-]+$`)

func installArgs(k Known) ([]string, error) {
	const prefix = "npm install -g "
	if !strings.HasPrefix(k.InstallHint, prefix) {
		return nil, errors.New("this agent does not have a supported package-manager installer")
	}
	pkg := strings.TrimSpace(strings.TrimPrefix(k.InstallHint, prefix))
	if !npmPackageName.MatchString(pkg) || strings.ContainsAny(pkg, " \t\r\n") {
		return nil, errors.New("invalid package name in agent registry")
	}
	return []string{"install", "--global", "--", pkg}, nil
}
