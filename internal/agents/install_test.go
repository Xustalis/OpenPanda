// SPDX-License-Identifier: AGPL-3.0-or-later

package agents

import (
	"context"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"sync"
	"testing"
)

func TestInstallArgsAllowsOnlyNpmPackage(t *testing.T) {
	got, err := installArgs(Known{InstallHint: "npm install -g @openai/codex"})
	if err != nil || !reflect.DeepEqual(got, []string{"install", "--global", "--", "@openai/codex"}) {
		t.Fatalf("installArgs = %v, %v", got, err)
	}
	for _, hint := range []string{
		"curl -fsSL https://example.invalid/install.sh | bash",
		"npm install -g example; touch /tmp/pwned",
		"npm install -g",
	} {
		if _, err := installArgs(Known{InstallHint: hint}); err == nil {
			t.Errorf("installArgs accepted %q", hint)
		}
	}
}

func TestInstallOnlyRegisteredOnce(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("shell fixture")
	}
	dir := t.TempDir()
	t.Setenv("PATH", dir)
	script := `#!/bin/sh
echo "$@" >> "$PATH/calls"
echo '#!/bin/sh' > "$PATH/codex"
/bin/chmod +x "$PATH/codex"
`
	if err := os.WriteFile(filepath.Join(dir, "npm"), []byte(script), 0755); err != nil {
		t.Fatal(err)
	}
	k, _ := ByName("codex")
	fake := k
	fake.InstallHint = "npm install -g another"
	if err := Install(context.Background(), fake); err == nil {
		t.Fatal("unregistered package accepted")
	}
	var wg sync.WaitGroup
	for range 5 {
		wg.Go(func() {
			if err := Install(context.Background(), k); err != nil {
				t.Error(err)
			}
		})
	}
	wg.Wait()
	data, err := os.ReadFile(filepath.Join(dir, "calls"))
	if err != nil || string(data) != "install --global -- @openai/codex\n" {
		t.Fatalf("unexpected installs %q %v", data, err)
	}
}
