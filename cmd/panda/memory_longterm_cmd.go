// SPDX-License-Identifier: AGPL-3.0-or-later

package main

import (
	"context"
	"database/sql"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

	"github.com/Xustalis/OpenPanda/internal/config"
	"github.com/Xustalis/OpenPanda/internal/memory"
	"github.com/Xustalis/OpenPanda/internal/security"
	"github.com/Xustalis/OpenPanda/internal/storage"
	"github.com/charmbracelet/x/term"
)

// memoryPassphrase reads the export passphrase. The environment wins so a
// scripted backup never has to drive a prompt, and the value is never echoed or
// logged — a passphrase that reaches a log file protects nothing.
func memoryPassphrase(confirm bool) (string, error) {
	if v := strings.TrimSpace(os.Getenv("OPENPANDA_MEMORY_PASSPHRASE")); v != "" {
		return v, nil
	}
	if !stdinIsTTY() {
		return "", errors.New("no passphrase: set OPENPANDA_MEMORY_PASSPHRASE or run on a terminal")
	}
	read := func(prompt string) (string, error) {
		fmt.Fprint(os.Stderr, prompt)
		pw, err := term.ReadPassword(os.Stdin.Fd())
		fmt.Fprintln(os.Stderr)
		if err != nil {
			return "", err
		}
		return strings.TrimSpace(string(pw)), nil
	}
	first, err := read("Memory export passphrase (input hidden): ")
	if err != nil {
		return "", err
	}
	if first == "" {
		return "", errors.New("empty passphrase")
	}
	if !confirm {
		return first, nil
	}
	again, err := read("Confirm passphrase: ")
	if err != nil {
		return "", err
	}
	if again != first {
		return "", errors.New("passphrases do not match")
	}
	return first, nil
}

func openLongTermMemoryStore(configPath string) (*memory.LongTermStore, func()) {
	cfg, err := config.Load(configPath)
	if err != nil {
		fatal("load config", err)
	}
	db, err := storage.Open(cfg.Storage.DBPath)
	if err != nil {
		fatal("open db", err)
	}
	if err := storage.Migrate(db); err != nil {
		_ = db.Close()
		fatal("migrate db", err)
	}
	return newRepairedLongTermStore(db), func() { _ = db.Close() }
}

// newRepairedLongTermStore opens the ten-year store and refills the lexical
// index once if the V92 migration emptied it. A failure here is not fatal: the
// command still works, it just cannot find what the index no longer holds.
func newRepairedLongTermStore(db *sql.DB) *memory.LongTermStore {
	st := memory.NewLongTermStore(db)
	if _, err := st.EnsureFTSIndex(context.Background()); err != nil {
		fmt.Fprintln(os.Stderr, "memory: rebuild the lexical index:", err)
	}
	return st
}

func runMemoryExport(args []string) {
	fs := flag.NewFlagSet("memory export", flag.ExitOnError)
	configPath := fs.String("config", cliConfigPath, "path to config.yaml")
	outPath := fs.String("out", "", "output JSON path (defaults to stdout)")
	encrypt := fs.Bool("encrypt", false, "seal the export with a passphrase-derived key")
	fs.Parse(reorderFlags(fs, args))

	st, closeDB := openLongTermMemoryStore(*configPath)
	defer closeDB()

	var w io.Writer = os.Stdout
	if *outPath != "" {
		f, err := os.OpenFile(*outPath, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o600)
		if err != nil {
			fatal("create export file", err)
		}
		defer f.Close()
		w = f
	}
	if *encrypt {
		pass, err := memoryPassphrase(true)
		if err != nil {
			fatal("read passphrase", err)
		}
		sealer, err := security.NewSealer(w, pass)
		if err != nil {
			fatal("seal export", err)
		}
		if err := st.ExportJSON(context.Background(), sealer); err != nil {
			fatal("export memory", err)
		}
		// Close writes the end marker; skipping it would leave an archive that
		// looks complete and fails only when someone tries to restore it.
		if err := sealer.Close(); err != nil {
			fatal("seal export", err)
		}
		return
	}
	if err := st.ExportJSON(context.Background(), w); err != nil {
		fatal("export memory", err)
	}
}

func runMemoryImport(args []string) {
	fs := flag.NewFlagSet("memory import", flag.ExitOnError)
	configPath := fs.String("config", cliConfigPath, "path to config.yaml")
	format := fs.String("format", "openpanda", "import format: openpanda | hermes | chatgpt | claude")
	inPath := fs.String("file", "", "input JSON file (or Hermes memory dir for --format hermes); defaults to stdin for JSON")
	fs.Parse(reorderFlags(fs, args))

	cfg, err := config.Load(*configPath)
	if err != nil {
		fatal("load config", err)
	}
	db, err := storage.Open(cfg.Storage.DBPath)
	if err != nil {
		fatal("open db", err)
	}
	defer db.Close()
	if err := storage.Migrate(db); err != nil {
		fatal("migrate db", err)
	}
	st := newRepairedLongTermStore(db)
	ctx := context.Background()

	switch strings.ToLower(strings.TrimSpace(*format)) {
	case "", "openpanda":
		var r io.Reader = os.Stdin
		if *inPath != "" {
			f, err := os.Open(*inPath)
			if err != nil {
				fatal("open import file", err)
			}
			defer f.Close()
			r = f
		}
		// A sealed archive is detected, not assumed: an export written before
		// encryption existed must still import, and one written after it must
		// never be read as a plain JSON stream.
		r, encrypted := security.PeekEncrypted(r)
		if encrypted {
			pass, perr := memoryPassphrase(false)
			if perr != nil {
				fatal("read passphrase", perr)
			}
			dec, derr := security.NewOpener(r, pass)
			if derr != nil {
				fatal("decrypt export", derr)
			}
			r = dec
		}
		vault := memory.NewVault(filepath.Join(filepath.Dir(cfg.Storage.MemoryPath), "vault"))
		rep, err := st.ImportJSON(ctx, r, vault)
		if err != nil {
			fatal("import memory", err)
		}
		if jsonOutput {
			emitJSON(map[string]int{
				"imported_events":   rep.Events,
				"imported_entries":  rep.Entries,
				"imported_episodes": rep.Episodes,
				"imported_facts":    rep.Facts,
			})
			return
		}
		fmt.Printf("imported %d events, %d entries, %d episodes and %d legacy facts\n", rep.Events, rep.Entries, rep.Episodes, rep.Facts)

	case "hermes":
		dir := strings.TrimSpace(*inPath)
		if dir == "" {
			dir = cfg.Storage.MemoryPath
		}
		if dir == "" {
			fatal("import hermes", fmt.Errorf("specify --file <hermes-memory-dir> or configure storage.memory_path"))
		}
		rep, err := st.ImportHermes(ctx, dir)
		if err != nil {
			fatal("import hermes memory", err)
		}
		if jsonOutput {
			emitJSON(rep)
			return
		}
		fmt.Printf("imported %d facts from Hermes (%s), skipped %d secrets\n", rep.ImportedFacts, dir, rep.SkippedSecrets)

	case "chatgpt", "claude":
		var r io.Reader = os.Stdin
		if *inPath != "" {
			f, err := os.Open(*inPath)
			if err != nil {
				fatal("open import file", err)
			}
			defer f.Close()
			r = f
		}
		var rep memory.ImportReport
		if strings.ToLower(strings.TrimSpace(*format)) == "chatgpt" {
			rep, err = st.ImportChatGPTJSON(ctx, r)
		} else {
			rep, err = st.ImportClaudeJSON(ctx, r)
		}
		if err != nil {
			fatal("import "+*format+" history", err)
		}
		if jsonOutput {
			emitJSON(rep)
			return
		}
		fmt.Printf("imported %d episodes from %s (skipped %d duplicates, %d secrets)\n",
			rep.ImportedEpisodes, rep.Format, rep.SkippedDuplicates, rep.SkippedSecrets)

	default:
		failUsage(2, fmt.Sprintf("unknown --format %q (expected openpanda, hermes, chatgpt, or claude)", *format), memoryUsage)
	}
}

func runMemoryForget(args []string) {
	fs := flag.NewFlagSet("memory forget", flag.ExitOnError)
	configPath := fs.String("config", cliConfigPath, "path to config.yaml")
	fs.Parse(reorderFlags(fs, args))
	if fs.NArg() != 1 {
		failUsage(2, "usage: panda memory forget <event-id>", memoryUsage)
	}
	eventID := fs.Arg(0)

	cfg, err := config.Load(*configPath)
	if err != nil {
		fatal("load config", err)
	}
	db, err := storage.Open(cfg.Storage.DBPath)
	if err != nil {
		fatal("open db", err)
	}
	defer db.Close()
	if err := storage.Migrate(db); err != nil {
		fatal("migrate db", err)
	}
	st := newRepairedLongTermStore(db)
	var vault *memory.Vault
	if strings.TrimSpace(cfg.Storage.MemoryPath) != "" {
		vault = memory.NewVault(cfg.Storage.MemoryPath + "/../vault")
	}
	var mounts []memory.VaultMount
	for _, vm := range cfg.Assistant.VaultMounts {
		if strings.TrimSpace(vm.Path) != "" {
			mounts = append(mounts, memory.VaultMount{Path: vm.Path, Mode: vm.Mode, Label: vm.Label})
		}
	}
	receipt, err := st.ForgetEventCascade(context.Background(), eventID, vault, mounts)
	if err != nil {
		fatal("forget memory event", err)
	}
	if jsonOutput {
		emitJSON(receipt)
		return
	}
	fmt.Printf("tombstoned and cascaded deletion for %s (receipt=%s, episodes=%d, vectors=%d, rebuilt=%d, hash chain preserved)\n",
		eventID, receipt.ReceiptID, receipt.DeletedEpisodes, receipt.DeletedVectors, len(receipt.RebuiltPeriods))
}

func runMemoryVerify(args []string) {
	fs := flag.NewFlagSet("memory verify", flag.ExitOnError)
	configPath := fs.String("config", cliConfigPath, "path to config.yaml")
	fs.Parse(reorderFlags(fs, args))

	st, closeDB := openLongTermMemoryStore(*configPath)
	defer closeDB()

	count, err := st.VerifyChain(context.Background())
	if err != nil {
		fatal("verify memory event chain", err)
	}
	if jsonOutput {
		emitJSON(map[string]any{"ok": true, "events_verified": count})
		return
	}
	fmt.Printf("memory event hash chain OK (%d events verified)\n", count)
}
