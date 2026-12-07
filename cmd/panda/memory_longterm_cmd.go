// SPDX-License-Identifier: AGPL-3.0-or-later

package main

import (
	"context"
	"flag"
	"fmt"
	"io"
	"os"

	"github.com/Xustalis/OpenPanda/internal/config"
	"github.com/Xustalis/OpenPanda/internal/memory"
	"github.com/Xustalis/OpenPanda/internal/storage"
)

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
	return memory.NewLongTermStore(db), func() { _ = db.Close() }
}

func runMemoryExport(args []string) {
	fs := flag.NewFlagSet("memory export", flag.ExitOnError)
	configPath := fs.String("config", cliConfigPath, "path to config.yaml")
	outPath := fs.String("out", "", "output JSON path (defaults to stdout)")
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
	if err := st.ExportJSON(context.Background(), w); err != nil {
		fatal("export memory", err)
	}
}

func runMemoryImport(args []string) {
	fs := flag.NewFlagSet("memory import", flag.ExitOnError)
	configPath := fs.String("config", cliConfigPath, "path to config.yaml")
	inPath := fs.String("file", "", "input JSON bundle path (defaults to stdin)")
	fs.Parse(reorderFlags(fs, args))

	st, closeDB := openLongTermMemoryStore(*configPath)
	defer closeDB()

	var r io.Reader = os.Stdin
	if *inPath != "" {
		f, err := os.Open(*inPath)
		if err != nil {
			fatal("open import file", err)
		}
		defer f.Close()
		r = f
	}
	nf, ne, err := st.ImportJSON(context.Background(), r)
	if err != nil {
		fatal("import memory", err)
	}
	if jsonOutput {
		emitJSON(map[string]int{"imported_facts": nf, "imported_episodes": ne})
		return
	}
	fmt.Printf("imported %d facts and %d episodes\n", nf, ne)
}

func runMemoryForget(args []string) {
	fs := flag.NewFlagSet("memory forget", flag.ExitOnError)
	configPath := fs.String("config", cliConfigPath, "path to config.yaml")
	fs.Parse(reorderFlags(fs, args))
	if fs.NArg() != 1 {
		failUsage(2, "usage: panda memory forget <event-id>", memoryUsage)
	}
	eventID := fs.Arg(0)

	st, closeDB := openLongTermMemoryStore(*configPath)
	defer closeDB()

	if err := st.ForgetEvent(context.Background(), eventID); err != nil {
		fatal("forget memory event", err)
	}
	if jsonOutput {
		emitJSON(map[string]any{"event_id": eventID, "tombstoned": true})
		return
	}
	fmt.Printf("tombstoned and wiped event %s (hash chain preserved)\n", eventID)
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
