// SPDX-License-Identifier: AGPL-3.0-or-later

package work

import (
	"context"
	"encoding/json"
	"fmt"
	"os/exec"
	"runtime"
	"strings"
	"time"
)

// UIElement is one interactive or structural node from the OS Accessibility tree
// (macOS System Events / Windows UIAutomation), giving Computer Use semantic
// element targeting before falling back to ephemeral pixel screenshots.
type UIElement struct {
	Ref   string `json:"ref"`
	Role  string `json:"role"`
	Name  string `json:"name,omitempty"`
	Value string `json:"value,omitempty"`
	X     int    `json:"x"`
	Y     int    `json:"y"`
	W     int    `json:"w"`
	H     int    `json:"h"`
}

// UISnapshot is a semantic snapshot of the frontmost (or named) desktop window.
type UISnapshot struct {
	Platform    string      `json:"platform"`
	AppName     string      `json:"app_name"`
	WindowTitle string      `json:"window_title,omitempty"`
	Elements    []UIElement `json:"elements"`
	CapturedAt  time.Time   `json:"captured_at"`
}

// FormatTree renders the snapshot as a compact semantic element list suitable
// for LLM Computer Use planning (analogous to ego-browser semantic snapshots).
func (s UISnapshot) FormatTree() string {
	var b strings.Builder
	fmt.Fprintf(&b, "App: %s | Window: %s (%s)\n", s.AppName, s.WindowTitle, s.Platform)
	for _, el := range s.Elements {
		label := strings.TrimSpace(el.Name)
		val := strings.TrimSpace(el.Value)
		if label != "" && val != "" && val != label {
			fmt.Fprintf(&b, "- [%s] %s %q val=%q @(%d,%d %dx%d)\n", el.Ref, el.Role, label, val, el.X, el.Y, el.W, el.H)
		} else {
			if label == "" {
				label = val
			}
			fmt.Fprintf(&b, "- [%s] %s %q @(%d,%d %dx%d)\n", el.Ref, el.Role, label, el.X, el.Y, el.W, el.H)
		}
	}
	return strings.TrimSpace(b.String())
}

// InspectUI captures the semantic OS Accessibility tree for the frontmost or
// specified desktop application inside a trusted local/mesh zone.
// Falls back cleanly with an actionable TCC/UIA diagnostic if permission is missing.
func (c *ComputerUseController) InspectUI(ctx context.Context, trustZone, appName string, maxElements int) (UISnapshot, error) {
	if err := ValidateTrustZone(trustZone); err != nil {
		return UISnapshot{}, err
	}
	if maxElements <= 0 {
		maxElements = 60
	}
	if c != nil && c.InspectFunc != nil {
		return c.InspectFunc(ctx, appName, maxElements)
	}
	timeout := 10 * time.Second
	if c != nil && c.Timeout > 0 {
		timeout = c.Timeout
	}
	runCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	switch runtime.GOOS {
	case "darwin":
		return inspectMacOSAccessibility(runCtx, appName, maxElements)
	case "windows":
		return inspectWindowsUIA(runCtx, appName, maxElements)
	default:
		return UISnapshot{}, fmt.Errorf("work: OS accessibility tree inspection not yet supported on %s; use ephemeral screenshot fallback", runtime.GOOS)
	}
}

func inspectMacOSAccessibility(ctx context.Context, appName string, maxElements int) (UISnapshot, error) {
	// JXA script querying macOS System Events Accessibility API (zero CGO).
	safeApp := strings.ReplaceAll(strings.TrimSpace(appName), `"`, `\"`)
	script := fmt.Sprintf(`
const se = Application("System Events");
let proc = null;
const want = "%s";
if (want !== "") {
  const matches = se.applicationProcesses.whose({name: want});
  if (matches.length > 0) proc = matches[0];
}
if (!proc) {
  const front = se.applicationProcesses.whose({frontmost: true});
  if (front.length > 0) proc = front[0];
}
if (!proc) { throw new Error("no accessible application process found"); }
const appName = proc.name();
let winTitle = "";
const out = [];
const maxN = %d;
if (proc.windows.length > 0) {
  const win = proc.windows[0];
  try { winTitle = String(win.name() || ""); } catch (e) {}
  const queue = [win];
  while (queue.length > 0 && out.length < maxN) {
    const node = queue.shift();
    let kids = [];
    try { kids = node.uiElements(); } catch (e) {}
    for (let i = 0; i < kids.length && out.length < maxN; i++) {
      const el = kids[i];
      let role = "", name = "", val = "";
      let pos = [0, 0], sz = [0, 0];
      try { role = String(el.role() || ""); } catch (e) {}
      try { name = String(el.name() || el.title() || el.description() || ""); } catch (e) {}
      try { const v = el.value(); if (v !== null && v !== undefined) val = String(v).slice(0, 80); } catch (e) {}
      try { pos = el.position(); sz = el.size(); } catch (e) {}
      if (role && (name || val || role.includes("Button") || role.includes("TextField") || role.includes("CheckBox"))) {
        out.push({ref: "@u" + (out.length + 1), role: role, name: name.slice(0, 80), value: val, x: Math.round(pos[0]||0), y: Math.round(pos[1]||0), w: Math.round(sz[0]||0), h: Math.round(sz[1]||0)});
      }
      if (queue.length < maxN * 2) queue.push(el);
    }
  }
}
JSON.stringify({platform: "darwin", app_name: appName, window_title: winTitle, elements: out});
`, safeApp, maxElements)

	cmd := exec.CommandContext(ctx, "osascript", "-l", "JavaScript", "-e", script)
	raw, err := cmd.CombinedOutput()
	if err != nil {
		return UISnapshot{}, fmt.Errorf("work: macOS accessibility inspect failed (grant Accessibility in System Settings -> Privacy & Security): %w: %s", err, strings.TrimSpace(string(raw)))
	}
	var snap UISnapshot
	if err := json.Unmarshal(bytesTrimSpace(raw), &snap); err != nil {
		return UISnapshot{}, fmt.Errorf("work: parse macOS accessibility JSON: %w", err)
	}
	snap.CapturedAt = time.Now()
	return snap, nil
}

func inspectWindowsUIA(ctx context.Context, appName string, maxElements int) (UISnapshot, error) {
	ps := fmt.Sprintf(`
Add-Type -AssemblyName UIAutomationClient
$root = [System.Windows.Automation.AutomationElement]::FocusedElement
if ($null -eq $root) { $root = [System.Windows.Automation.AutomationElement]::RootElement }
$cond = [System.Windows.Automation.Condition]::TrueCondition
$els = $root.FindAll([System.Windows.Automation.TreeScope]::Descendants, $cond)
$out = @()
$i = 0
foreach ($e in $els) {
  if ($i -ge %d) { break }
  $r = $e.Current.BoundingRectangle
  $name = $e.Current.Name
  $role = $e.Current.ControlType.ProgrammaticName
  if ($name -or $role -match "Button|Edit|CheckBox") {
    $i++
    $out += [pscustomobject]@{ref="@u$i"; role=$role; name=$name; value=""; x=[int]$r.X; y=[int]$r.Y; w=[int]$r.Width; h=[int]$r.Height}
  }
}
@{platform="windows"; app_name="%s"; window_title=$root.Current.Name; elements=$out} | ConvertTo-Json -Depth 4 -Compress
`, maxElements, strings.ReplaceAll(appName, `"`, `\"`))
	cmd := exec.CommandContext(ctx, "powershell", "-NoProfile", "-Command", ps)
	raw, err := cmd.CombinedOutput()
	if err != nil {
		return UISnapshot{}, fmt.Errorf("work: Windows UIA inspect failed: %w: %s", err, strings.TrimSpace(string(raw)))
	}
	var snap UISnapshot
	if err := json.Unmarshal(bytesTrimSpace(raw), &snap); err != nil {
		return UISnapshot{}, fmt.Errorf("work: parse Windows UIA JSON: %w", err)
	}
	snap.CapturedAt = time.Now()
	return snap, nil
}

func bytesTrimSpace(b []byte) []byte {
	return []byte(strings.TrimSpace(string(b)))
}
