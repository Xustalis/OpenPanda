// SPDX-License-Identifier: AGPL-3.0-or-later

package main

// Command init bootstraps a new node in a single question. Hardware
// detection (detectCard) fills in the node name (hostname), resource class,
// and kind — plus a VM identity when the host probes as a guest — so the
// only prompt left is whether to configure a model now (Enter = skip; the
// web settings page can do it later). Two flags drop even that question:
//
//	panda init                    # one question, Enter-first defaults
//	panda init --defaults         # zero prompts; model section baked in from
//	                              # OPENPANDA_MODEL_API_KEY / OPENPANDA_MODEL when set
//	panda init --non-interactive  # CI: never wait for input (auto when stdin
//	                              # is not a terminal)
//	panda init --config ./config.yaml --card ./capabilities.yaml
import (
	"bufio"
	"context"
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"time"

	"github.com/charmbracelet/x/term"

	"github.com/Xustalis/OpenPanda/internal/config"
	"github.com/Xustalis/OpenPanda/internal/entry"
	"github.com/Xustalis/OpenPanda/internal/hwinfo"
	"github.com/Xustalis/OpenPanda/internal/i18n"
	"github.com/Xustalis/OpenPanda/internal/providers"
	"gopkg.in/yaml.v3"
)

func runInit(args []string) {
	fs := flag.NewFlagSet("init", flag.ExitOnError)
	configPath := fs.String("config", cliConfigPath, "path to write config.yaml (default: user config dir)")
	cardPath := fs.String("card", cliCardPath, "path to write capabilities.yaml (default: <config dir>/capabilities.yaml)")
	defaultsMode := fs.Bool("defaults", false,
		"zero prompts: take every detected/default value; the model section is baked in from OPENPANDA_MODEL_API_KEY / OPENPANDA_MODEL when set, otherwise left for the web settings page")
	nonInteractive := fs.Bool("non-interactive", false,
		"CI: never wait for input — every would-be prompt takes its default (model setup skipped); auto-enabled when stdin is not a terminal. Unlike --defaults, env model vars are NOT written into the file (the daemon still reads them live at startup)")
	force := fs.Bool("force", false,
		"rewrite an existing config: back up to <path>.bak first, keep your settings, re-detect node name/resource class/kind")
	fs.Parse(reorderFlags(fs, args))
	rejectExtraArgs(fs, "usage: panda init [--defaults | --non-interactive] [--force]")

	loc := i18n.Detect()
	target := resolveInitConfigPath(*configPath)
	// An explicit --config is a self-contained instance request. The default
	// storage paths point at the user data dir, so two such configs silently
	// shared one database (and one node identity). Colocate the data with the
	// config instead; the --force merge below still lets a preserved custom
	// storage section win.
	explicitConfig := strings.TrimSpace(*configPath) != ""

	// --force snapshots the old file before anything else runs: whatever the
	// rest of init does, the user's previous settings survive on disk.
	var oldRaw []byte
	if exists(target) {
		if !*force {
			fmt.Println(i18n.Tf(loc, "init.exists", "path", target))
			os.Exit(1)
		}
		var err error
		oldRaw, err = os.ReadFile(target)
		if err != nil {
			fatal("read existing config", err)
		}
	}

	// The hardware scan replaces the node prompts: name from the hostname,
	// resource class from RAM, kind from the VM probe (identity only then).
	card := detectCard()
	def := config.Default()
	def.Node.Name = orDefault(card.Device, def.Node.Name)
	def.Node.ResourceClass = orDefault(card.ResourceClass, def.Node.ResourceClass)
	def.Node.Kind = config.NodeKindPhysical
	if detectVM() {
		def.Node.Kind = config.NodeKindVM
		def.Node.Identity = autoVMIdentity()
	}
	if explicitConfig {
		rebaseInitStorage(def, filepath.Dir(target))
		fmt.Println(i18n.Tf(loc, "init.data.local", "path", filepath.Dir(target)))
	}
	fmt.Println(i18n.Tf(loc, "init.node.summary", "name", def.Node.Name,
		"class", def.Node.ResourceClass, "kind", def.Node.Kind))
	if def.Node.Kind == config.NodeKindVM {
		fmt.Println(i18n.Tf(loc, "init.node.vm", "identity", def.Node.Identity))
	}

	// Seed the mesh secret up front: without it the WS listener refuses
	// inbound peers, and previously it only appeared when the user first ran
	// `panda pair`/`nodes add`. Generating here costs nothing — a node that
	// later joins an existing mesh adopts the inviter's secret via pair,
	// overwriting this one.
	if secret, err := generateSharedSecret(); err == nil {
		def.Network.SharedSecret = secret
		fmt.Println(i18n.T(loc, "init.secret.gen"))
	} else {
		fatal("generate shared secret", err)
	}

	// Model setup is the single question. --defaults, --non-interactive, and
	// a non-TTY stdin all answer it with the default (skip) without reading.
	modelConfigured := false
	switch {
	case *defaultsMode:
		if adoptEnvModel(def) {
			modelConfigured = true
			fmt.Println(i18n.T(loc, "init.model.env"))
		}
	case *nonInteractive || !stdinIsTTY():
		// Nothing to ask: defaults only, never block on input.
	default:
		in := bufio.NewReader(os.Stdin)
		modelConfigured = interactiveModelSetup(in, def, loc)
	}
	if !modelConfigured {
		// No model chosen: write an empty model section rather than the
		// built-in defaults. A copied-in vendor endpoint would masquerade as
		// the user's own choice on every surface that reads this file.
		def.Model = config.ModelConfig{}
		fmt.Println(i18n.T(loc, "init.model.skipped"))
	}

	// --force merge: the previous file is unmarshalled over the fresh
	// defaults, so every setting it spells out survives (network, peers,
	// model, UI, …) while keys it never had keep this version's defaults.
	// The machine-observed node fields are then re-asserted — re-detecting
	// them is the point of re-running init — and a freshly answered model
	// question wins over the preserved section.
	if oldRaw != nil {
		bak := target + ".bak"
		if err := os.WriteFile(bak, oldRaw, 0o600); err != nil {
			fatal("backup config", err)
		}
		fmt.Println(i18n.Tf(loc, "init.force.backup", "path", bak))
		if mergePreservedConfig(oldRaw, def, modelConfigured) {
			fmt.Println(i18n.T(loc, "init.force.kept"))
		} else {
			fmt.Println(i18n.T(loc, "init.force.unmergeable"))
		}
	}

	// Belt and braces: never write a config the node would refuse to load.
	if err := def.Validate(); err != nil {
		fatal("validate config", err)
	}

	if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
		fatal("create config dir", err)
	}
	data, err := yaml.Marshal(def)
	if err != nil {
		fatal("render config", err)
	}
	if err := os.WriteFile(target, data, 0o600); err != nil {
		fatal("write config", err)
	}
	// WriteFile's perm applies only on create; a --force rewrite truncates an
	// existing file and inherits its mode, so a 0644 hand-edited config would
	// keep leaking the secret inside to group/other readers.
	_ = os.Chmod(target, 0o600)
	fmt.Println(i18n.Tf(loc, "init.config.written", "path", target))
	// The default reaches the LAN — the first thing a second device needs,
	// and the one fact about a new node a person should not have to learn by
	// reading config.yaml. Said where the file is named; a preserved or chosen
	// mode other than lan is the operator's own and needs no announcement.
	if def.Network.Exposure() == config.ExposureLAN {
		fmt.Println(i18n.T(loc, "init.exposure.lan"))
	}

	// Capability card next to the config unless the user named one.
	cardOut := *cardPath
	if cardOut == "" {
		cardOut = filepath.Join(filepath.Dir(target), "capabilities.yaml")
	}
	cardData, err := yaml.Marshal(card)
	if err != nil {
		fatal("render card", err)
	}
	// The card is user-edited too — --force backs it up before overwriting,
	// same contract as the config.
	if *force && exists(cardOut) {
		if old, err := os.ReadFile(cardOut); err == nil {
			bak := cardOut + ".bak"
			if werr := os.WriteFile(bak, old, 0o644); werr == nil {
				fmt.Println(i18n.Tf(loc, "init.force.cardbak", "path", bak))
			}
		}
	}
	if err := os.WriteFile(cardOut, cardData, 0o644); err != nil {
		fatal("write card", err)
	}
	fmt.Println(i18n.Tf(loc, "init.card.written", "path", cardOut))

	fmt.Println(i18n.T(loc, "init.next"))
}

// rebaseInitStorage points every default storage path at dir, so an explicit
// --config produces a self-contained instance instead of a second config file
// sharing the user data directory's database and node identity. A --force
// merge applies the old file afterwards; a storage section the user spelled
// out there still wins.
func rebaseInitStorage(def *config.Config, dir string) {
	def.Storage.DBPath = filepath.Join(dir, "openpanda.db")
	def.Storage.ContextPath = filepath.Join(dir, "data", "context")
	def.Storage.MemoryPath = filepath.Join(dir, "memory")
	def.Storage.ProjectsPath = filepath.Join(dir, "projects")
	def.Storage.SkillsPath = filepath.Join(dir, "skills")
	def.Storage.WorkPath = dir
	if def.Storage.ArtifactPath != "" {
		def.Storage.ArtifactPath = filepath.Join(dir, "artifacts")
	}
}

// mergePreservedConfig folds a previous config file into the freshly-built
// one for `init --force`: the old bytes unmarshal over the fresh defaults,
// so every key the old file spelled out survives (network, peers, model, UI,
// …) while keys it never had keep this version's defaults. The machine-
// observed node fields are re-asserted afterwards — re-detecting them is the
// point of re-running init — and a freshly answered model question wins over
// the preserved section. Reports false when the old file won't parse (the
// caller then keeps the fresh config; the backup is already on disk).
func mergePreservedConfig(oldRaw []byte, def *config.Config, modelConfigured bool) bool {
	merged := *def
	if err := yaml.Unmarshal(oldRaw, &merged); err != nil {
		return false
	}
	merged.Node.Name = def.Node.Name
	merged.Node.ResourceClass = def.Node.ResourceClass
	merged.Node.Kind = def.Node.Kind
	if merged.Node.Identity == "" {
		merged.Node.Identity = def.Node.Identity
	}
	// Exposure is resolved from the old document, not inherited from the
	// fresh defaults: a pre-0.1.5 file that only declared listen_addr is
	// legacy, and letting it fall through to the default "loopback" would
	// narrow a node the operator had deliberately exposed.
	merged.Network.ExposureMode = config.ResolveExposure(oldRaw)
	if modelConfigured {
		merged.Model = def.Model
	}
	*def = merged
	return true
}

// askYes prints question with a [y/N] hint and reports whether the answer
// means yes. Empty input — the shown default — means no.
func askYes(in *bufio.Reader, question string) bool {
	fmt.Printf("%s [y/N]: ", question)
	s, _ := in.ReadString('\n')
	switch strings.ToLower(strings.TrimSpace(s)) {
	case "y", "yes", "是", "好", "行", "はい", "sí", "si", "ja", "j":
		return true
	}
	return false
}

// adoptEnvModel copies the model env vars into the generated config so a
// --defaults run bakes them into the file. The documented vars are adopted;
// every other OPENPANDA_MODEL_* override keeps applying live at config load
// time, exactly as before. Env values that name no endpoint get the provider
// catalogue's recommended first entry — an explicit env var is a user choice,
// unlike a silent built-in default.
func adoptEnvModel(def *config.Config) bool {
	adopted := false
	if v := os.Getenv("OPENPANDA_MODEL_API_KEY"); v != "" {
		def.Model.APIKey = v
		adopted = true
	}
	if v := os.Getenv("OPENPANDA_MODEL"); v != "" {
		def.Model.Model = v
		adopted = true
	}
	if v := os.Getenv("OPENPANDA_MODEL_BASE_URL"); v != "" {
		def.Model.BaseURL = v
		adopted = true
	}
	if v := os.Getenv("OPENPANDA_MODEL_API_TYPE"); v != "" {
		def.Model.APIType = v
		adopted = true
	}
	if !adopted {
		return false
	}
	if def.Model.Provider == "" && def.Model.BaseURL == "" {
		if all := providers.All(); len(all) > 0 {
			sel := all[0]
			def.Model.Provider = sel.ID
			def.Model.APIType = sel.APIType
			def.Model.BaseURL = sel.BaseURL
			def.Model.NoAuth = sel.NoAuth
			if def.Model.Model == "" {
				def.Model.Model = sel.DefaultModel
			}
			if ctx := sel.ContextFor(def.Model.Model); ctx > 0 {
				def.Model.ContextWindow = ctx
			}
			if mt := sel.AutoMaxTokens(def.Model.Model); mt > 0 {
				def.Model.MaxTokens = mt
			}
		}
	}
	return true
}

// vmVendorKeywords are the hypervisor vendor markers probed in platform
// identification strings when deciding whether the host is a VM guest.
var vmVendorKeywords = []string{
	"vmware", "virtualbox", "parallels", "kvm", "qemu",
	"xen", "hyper-v", "hyperv", "bhyve", "virtual machine",
}

// detectVM best-effort reports whether this machine is a VM guest, so init
// can preset node.kind=vm and an identity without asking. On macOS
// kern.hv_support is useless as a signal — it is 1 on every Apple Silicon
// Mac (the OS itself runs on Apple's hypervisor), so vendor strings are
// matched instead. On Linux the cpuinfo hypervisor flag or DMI names decide.
// On Windows the BIOS vendor keys in the registry carry the same DMI strings.
func detectVM() bool {
	switch runtime.GOOS {
	case "darwin":
		blob := strings.ToLower(hwinfo.Probe("sysctl", "-n", "hw.model") + " " +
			hwinfo.Probe("ioreg", "-rn", "IOPlatformExpertDevice"))
		return containsAny(blob, vmVendorKeywords)
	case "linux":
		if hwinfo.Probe("sh", "-c", "grep -m1 hypervisor /proc/cpuinfo") != "" {
			return true
		}
		blob := strings.ToLower(hwinfo.Probe("sh", "-c",
			"cat /sys/class/dmi/id/product_name /sys/class/dmi/id/sys_vendor 2>/dev/null"))
		return containsAny(blob, vmVendorKeywords)
	case "windows":
		blob := strings.ToLower(hwinfo.Probe("reg", "query",
			`HKLM\HARDWARE\DESCRIPTION\System\BIOS`, "/s"))
		return containsAny(blob, vmVendorKeywords)
	}
	return false
}

// containsAny reports whether s contains any of the keywords.
func containsAny(s string, keywords []string) bool {
	for _, kw := range keywords {
		if strings.Contains(s, kw) {
			return true
		}
	}
	return false
}

// autoVMIdentity derives a stable VM identity without prompting: the
// hostname with a vm- prefix keeps it distinct from the physical host's
// fingerprint; the machine identity is the fallback when the hostname is
// unknown.
func autoVMIdentity() string {
	if h := hwinfo.Hostname(); h != "" && h != "unknown-host" {
		return "vm-" + h
	}
	return config.MachineIdentity()
}

// resolveInitConfigPath picks where init writes: an explicit flag or
// OPENPANDA_CONFIG_PATH wins, then a user-writable user config dir, then the
// system default. This matches ResolvePath's read order, so a config written
// here is read back automatically by `panda web` and the daemon.
func resolveInitConfigPath(explicit string) string {
	if explicit != "" {
		return explicit
	}
	if env := os.Getenv("OPENPANDA_CONFIG_PATH"); env != "" {
		return env
	}
	if p, err := config.UserConfigPath(); err == nil {
		return p
	}
	return config.DefaultPath
}

func exists(p string) bool {
	_, err := os.Stat(p)
	return err == nil
}

func orDefault(v, fallback string) string {
	if v == "" {
		return fallback
	}
	return v
}

// interactiveModelSetup is init's one question. The provider list comes from
// the providers registry — the same catalogue `panda model add` and the web
// settings page offer — so init can never drift onto a retired endpoint or
// model id again. Enter keeps the catalogue's first entry (DeepSeek).
func interactiveModelSetup(in *bufio.Reader, def *config.Config, loc i18n.Locale) bool {
	if !askYes(in, i18n.T(loc, "init.model.ask")) {
		return false
	}
	all := providers.All()
	fmt.Println()
	fmt.Println(i18n.T(loc, "init.model.pick"))
	for i, p := range all {
		label := p.Label
		if p.BaseURL != "" {
			label += " (" + p.BaseURL + ")"
		}
		mark := "  "
		if i == 0 {
			mark = "* " // the catalogue's recommended first entry
		}
		fmt.Printf(" %s%d) %s\n", mark, i+1, label)
	}
	fmt.Printf("%s [1]: ", i18n.T(loc, "init.model.choice"))
	choice, _ := in.ReadString('\n')
	choice = strings.TrimSpace(choice)

	sel := all[0]
	if choice != "" {
		if n, err := strconv.Atoi(choice); err == nil && n >= 1 && n <= len(all) {
			sel = all[n-1]
		} else if p, ok := providers.Lookup(strings.ToLower(choice)); ok {
			sel = p
		} else {
			fmt.Println(i18n.T(loc, "init.invalid"))
			sel = all[0]
		}
	}

	if sel.ID == "custom" {
		// No catalogue values: ask for the wire dialect and endpoint.
		fmt.Printf("API Type (openai/anthropic/responses/google) [openai]: ")
		t, _ := in.ReadString('\n')
		switch strings.ToLower(strings.TrimSpace(t)) {
		case config.APITypeAnthropic, config.APITypeResponses, config.APITypeGoogle:
			sel.APIType = strings.ToLower(strings.TrimSpace(t))
		default:
			sel.APIType = config.APITypeOpenAI
		}
		fmt.Printf("Base URL: ")
		u, _ := in.ReadString('\n')
		sel.BaseURL = strings.TrimSpace(u)
		sel.DefaultModel = "default"
	}

	fmt.Printf("Model Name [%s]: ", sel.DefaultModel)
	modelName, _ := in.ReadString('\n')
	modelName = strings.TrimSpace(modelName)
	if modelName == "" {
		modelName = sel.DefaultModel
	}

	var apiKey string
	if !sel.NoAuth {
		fmt.Print("API Key (输入隐藏 / input hidden): ")
		if stdinIsTTY() {
			pw, err := term.ReadPassword(os.Stdin.Fd())
			fmt.Println()
			if err == nil {
				apiKey = strings.TrimSpace(string(pw))
			}
		}
		if apiKey == "" {
			k, _ := in.ReadString('\n')
			apiKey = strings.TrimSpace(k)
		}
	}

	def.Model.Provider = sel.ID
	def.Model.APIType = sel.APIType
	def.Model.BaseURL = sel.BaseURL
	def.Model.Model = modelName
	def.Model.APIKey = apiKey
	def.Model.NoAuth = sel.NoAuth
	if ctx := sel.ContextFor(modelName); ctx > 0 {
		def.Model.ContextWindow = ctx
	}
	if mt := sel.AutoMaxTokens(modelName); mt > 0 {
		def.Model.MaxTokens = mt
	}

	// Prove the key before declaring the node ready. init used to write any
	// pasted string and print "You're ready"; a typo surfaced on the first
	// ask, sometimes days later. The catalogue path is interactive, so a
	// failed probe asks instead of silently saving.
	if !sel.NoAuth && apiKey != "" {
		fmt.Println(i18n.T(loc, "init.model.testing"))
		reply, err := probeModelEndpoint(def.Model)
		if err != nil {
			fmt.Println(i18n.Tf(loc, "init.model.testFail", "err", err.Error()))
			if !askYes(in, i18n.T(loc, "init.model.saveAnyway")) {
				return false
			}
		} else {
			fmt.Println(i18n.Tf(loc, "init.model.testOk", "reply", strings.TrimSpace(reply)))
		}
	}
	return true
}

// probeModelEndpoint runs the same one-word completion the runtime uses to
// prove a model entry. A short timeout keeps init usable on a flaky network;
// the caller decides whether to save despite the failure.
func probeModelEndpoint(mc config.ModelConfig) (string, error) {
	client, err := entry.NewClient(mc)
	if err != nil {
		return "", err
	}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	return client.Complete(ctx, "You are a connectivity test.", "Reply with exactly: OK")
}
