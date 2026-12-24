// SPDX-License-Identifier: AGPL-3.0-or-later

package work

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"time"

	"github.com/Xustalis/OpenPanda/internal/security"
)

var (
	// ErrTrustZoneDenied is returned when a non-mesh/non-local caller attempts desktop automation.
	ErrTrustZoneDenied = errors.New("work: computer-use requires mesh or local trust zone")
	// ErrInputGrantRequired is returned when desktop input runs without an explicit Tier-2 grant.
	ErrInputGrantRequired = errors.New("work: desktop input requires explicit Tier-2 grant")
	// ErrInvalidInputVerb is returned for unsupported panda-input verbs.
	ErrInvalidInputVerb = errors.New("work: invalid desktop input verb")
)

var allowedInputVerbs = map[string]bool{
	"move":     true,
	"click":    true,
	"dblclick": true,
	"type":     true,
	"key":      true,
	"scroll":   true,
	"pos":      true,
}

// ComputerUseController wraps OpenPanda's existing panda-screen and panda-input
// actuator drivers with v0.2.0 security guarantees:
//   - Hard mesh/local trust-zone check (fail-closed).
//   - Ephemeral screenshot capture that is ALWAYS deleted immediately after use
//     (never persisted to memory_events, memory_facts, or long-term artifacts).
//   - Explicit Tier-2 grant requirement and verb allowlisting for panda-input.
type ComputerUseController struct {
	ScreenBin   string
	InputBin    string
	Timeout     time.Duration
	InspectFunc func(ctx context.Context, appName string, maxElements int) (UISnapshot, error) // optional override for tests
}

// NewComputerUseController locates panda-screen and panda-input under driversDir
// or PATH. Empty paths are allowed when explicit binaries are injected in tests.
func NewComputerUseController(driversDir string) *ComputerUseController {
	return &ComputerUseController{
		ScreenBin: resolveDriverBinary(driversDir, "panda-screen"),
		InputBin:  resolveDriverBinary(driversDir, "panda-input"),
		Timeout:   20 * time.Second,
	}
}

func resolveDriverBinary(driversDir, base string) string {
	candidates := []string{base}
	if runtime.GOOS == "windows" {
		candidates = []string{base + ".ps1", base + ".exe", base}
	}
	if strings.TrimSpace(driversDir) != "" {
		for _, c := range candidates {
			p := filepath.Join(driversDir, c)
			if st, err := os.Stat(p); err == nil && !st.IsDir() {
				return p
			}
		}
	}
	if p, err := exec.LookPath(base); err == nil {
		return p
	}
	return ""
}

// ValidateTrustZone enforces that computer-use runs ONLY within trusted local or mesh nodes.
func ValidateTrustZone(zone string) error {
	switch strings.ToLower(strings.TrimSpace(zone)) {
	case "local", "mesh":
		return nil
	default:
		return fmt.Errorf("%w: got %q", ErrTrustZoneDenied, zone)
	}
}

// WithEphemeralScreen captures a temporary desktop screenshot inside the caller's
// trust zone, invokes fn with the temporary file path and raw bytes, and ALWAYS
// deletes the file before returning so sensitive screen contents never linger on disk.
func (c *ComputerUseController) WithEphemeralScreen(
	ctx context.Context,
	trustZone string,
	display string,
	fn func(path string, pngBytes []byte) error,
) error {
	if err := ValidateTrustZone(trustZone); err != nil {
		return err
	}
	if c == nil || strings.TrimSpace(c.ScreenBin) == "" {
		return errors.New("work: panda-screen driver not found")
	}
	if fn == nil {
		return errors.New("work: ephemeral screen callback is required")
	}

	tmpFile, err := os.CreateTemp("", "panda-ephemeral-screen-*.png")
	if err != nil {
		return fmt.Errorf("work: create ephemeral screenshot temp file: %w", err)
	}
	tmpPath := tmpFile.Name()
	_ = tmpFile.Close()
	// Hard invariant: screenshot is ALWAYS removed before this call returns.
	defer func() {
		_ = os.Remove(tmpPath)
	}()

	timeout := c.Timeout
	if timeout <= 0 {
		timeout = 20 * time.Second
	}
	runCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	args := []string{"--out", tmpPath}
	if strings.TrimSpace(display) != "" {
		args = append(args, "--display", strings.TrimSpace(display))
	}
	cmd := exec.CommandContext(runCtx, c.ScreenBin, args...)
	cmd.Env = filteredSubprocessEnv()
	if out, err := cmd.CombinedOutput(); err != nil {
		return fmt.Errorf("work: panda-screen failed: %w (%s)", err, security.Redact(strings.TrimSpace(string(out))))
	}
	data, err := os.ReadFile(tmpPath)
	if err != nil {
		return fmt.Errorf("work: read ephemeral screenshot: %w", err)
	}
	return fn(tmpPath, data)
}

// ExecuteInput invokes panda-input with strict trust-zone, Tier-2 grant, and verb validation.
func (c *ComputerUseController) ExecuteInput(
	ctx context.Context,
	trustZone string,
	tier2Granted bool,
	verb string,
	args ...string,
) (string, error) {
	if err := ValidateTrustZone(trustZone); err != nil {
		return "", err
	}
	if !tier2Granted {
		return "", ErrInputGrantRequired
	}
	verb = strings.ToLower(strings.TrimSpace(verb))
	if !allowedInputVerbs[verb] {
		return "", fmt.Errorf("%w: %q", ErrInvalidInputVerb, verb)
	}
	if verb == "type" && security.ClassifySensitivity(strings.Join(args, " ")) == security.SensitivityS0 {
		return "", security.ErrS0Blocked
	}
	if c == nil || strings.TrimSpace(c.InputBin) == "" {
		return "", errors.New("work: panda-input driver not found")
	}
	timeout := c.Timeout
	if timeout <= 0 {
		timeout = 20 * time.Second
	}
	runCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	fullArgs := append([]string{verb}, args...)
	cmd := exec.CommandContext(runCtx, c.InputBin, fullArgs...)
	cmd.Env = filteredSubprocessEnv()
	out, err := cmd.CombinedOutput()
	redacted := security.Redact(strings.TrimSpace(string(out)))
	if err != nil {
		return redacted, fmt.Errorf("work: panda-input %s failed: %w (%s)", verb, err, redacted)
	}
	return redacted, nil
}
