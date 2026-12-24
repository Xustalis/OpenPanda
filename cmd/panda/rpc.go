// SPDX-License-Identifier: AGPL-3.0-or-later

package main

// `panda rpc` — a newline-delimited-JSON protocol over stdin/stdout for
// embedding OpenPanda into other processes (the "RPC mode" pi exposes and
// SDK consumers wrap). One request is served at a time: ask semantics are
// inherently sequential per session, and serialization keeps ordering
// guarantees trivial for callers.
//
// Wire format:
//
//	request:  {"id": <any JSON value>, "method": "<name>", "params": {...}}
//	event:    {"id": <same>, "event": "delta"|"status"|"reasoning", "data": {...}}
//	response: {"id": <same>, "result": {...}}   or   {"id": <same>, "error": {"message": "..."}}
//
// Methods:
//
//	status                                  → {version, model, work_path, sessions_dir}
//	ask {prompt, session_id?, work_dir?, authorize?}
//	                                        → events, then result = ask outcome
//	session.list {}                         → [session]
//	session.get {id}                        → session
//	session.new {title?, project?}          → session
//	session.fork {id, at?}                  → child session
//	convo.get {}                            → bare-mode conversation turns

import (
	"bufio"
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"os"

	"github.com/Xustalis/OpenPanda/internal/askengine"
	"github.com/Xustalis/OpenPanda/internal/config"
	"github.com/Xustalis/OpenPanda/internal/entry"
	"github.com/Xustalis/OpenPanda/internal/i18n"
	projectstore "github.com/Xustalis/OpenPanda/internal/projects"
	"github.com/Xustalis/OpenPanda/internal/security"
	"github.com/Xustalis/OpenPanda/internal/sessions"
	versionpkg "github.com/Xustalis/OpenPanda/internal/version"
)

type rpcRequest struct {
	ID     json.RawMessage `json:"id"`
	Method string          `json:"method"`
	Params json.RawMessage `json:"params"`
}

type rpcServer struct {
	ctx        context.Context
	cfg        *config.Config
	configPath string
	cardPath   string
	mcpCmd     string
	store      *sessions.Store
	engine     *askengine.Engine // built lazily on the first ask
	out        *bufio.Writer
}

func (s *rpcServer) baseContext() context.Context {
	if s.ctx != nil {
		return s.ctx
	}
	return context.Background()
}

func runRPC(args []string) {
	fs := flag.NewFlagSet("rpc", flag.ExitOnError)
	configPath := fs.String("config", cliConfigPath, "path to config.yaml")
	cardPath := fs.String("card", cardFlagDefault(), "path to capabilities.yaml")
	mcpCmd := fs.String("mcp", cliMCP, "MCP server command (space-separated)")
	fs.Parse(reorderFlags(fs, args))
	rejectExtraArgs(fs, "usage: panda rpc [--card F] [--mcp CMD]")
	cfg, err := config.Load(*configPath)
	if err != nil {
		fatal("load config", err)
	}
	ctx, stop := shutdownContext()
	defer stop()
	undoClose := context.AfterFunc(ctx, func() { _ = os.Stdin.Close() })
	defer undoClose()
	srv := &rpcServer{
		ctx:        ctx,
		cfg:        cfg,
		configPath: *configPath,
		cardPath:   *cardPath,
		mcpCmd:     *mcpCmd,
		store:      sessions.NewStore(sessionStoreRoot(cfg)),
		out:        bufio.NewWriter(os.Stdout),
	}
	defer srv.out.Flush()
	defer func() {
		if srv.engine != nil {
			srv.engine.Close()
		}
	}()

	sc := bufio.NewScanner(os.Stdin)
	sc.Buffer(make([]byte, 64*1024), 4*1024*1024)
	for sc.Scan() {
		if ctx.Err() != nil {
			break
		}
		line := sc.Bytes()
		if len(line) == 0 {
			continue
		}
		var req rpcRequest
		if err := json.Unmarshal(line, &req); err != nil {
			srv.replyError(nil, "invalid JSON request")
			continue
		}
		srv.dispatch(&req)
	}
	// A scan error (a line over the 4 MiB cap, or an I/O fault) ends the loop
	// silently — the embedder sees only EOF. Say why on stderr so it is not
	// indistinguishable from a clean shutdown.
	if err := sc.Err(); err != nil && ctx.Err() == nil {
		fmt.Fprintf(os.Stderr, "panda rpc: input error: %v\n", err)
	}
}

func scrubSessionForRPC(sess *sessions.Session, redact *security.RedactionSession) *sessions.Session {
	if sess == nil || redact == nil {
		return sess
	}
	cp := *sess
	cp.Title = redact.SanitizeOutbound(cp.Title)
	cp.Summary = redact.SanitizeOutbound(cp.Summary)
	if len(sess.Turns) > 0 {
		cp.Turns = make([]sessions.Turn, len(sess.Turns))
		for i, t := range sess.Turns {
			t.Text = redact.SanitizeOutbound(t.Text)
			t.Warning = redact.SanitizeOutbound(t.Warning)
			t.Delivery = redact.SanitizeOutbound(t.Delivery)
			t.Verdict = redact.SanitizeOutbound(t.Verdict)
			t.Thought = redact.SanitizeOutbound(t.Thought)
			t.ErrDetail = redact.SanitizeOutbound(t.ErrDetail)
			t.Intelligence = nil
			cp.Turns[i] = t
		}
	}
	return &cp
}

func scrubConvoTurnsForRPC(turns []entry.Turn, redact *security.RedactionSession) []entry.Turn {
	if redact == nil || len(turns) == 0 {
		return turns
	}
	out := make([]entry.Turn, len(turns))
	for i, t := range turns {
		t.Content = redact.SanitizeOutbound(t.Content)
		out[i] = t
	}
	return out
}

func (s *rpcServer) dispatch(req *rpcRequest) {
	switch req.Method {
	case "status":
		s.reply(req.ID, map[string]any{
			"version":      versionpkg.Version,
			"model":        s.cfg.Model.Model,
			"work_path":    s.cfg.Storage.WorkPath,
			"sessions_dir": sessionStoreRoot(s.cfg),
		})
	case "session.list":
		var p struct {
			IncludePersonalMemory bool `json:"include_personal_memory"`
		}
		if !s.params(req, &p) {
			return
		}
		list, err := s.store.List()
		if err != nil {
			s.replyError(req.ID, err.Error())
			return
		}
		if list == nil {
			list = []*sessions.Session{}
		}
		if !p.IncludePersonalMemory {
			redact := security.NewRedactionSession()
			scrubbed := make([]*sessions.Session, len(list))
			for i, sess := range list {
				scrubbed[i] = scrubSessionForRPC(sess, redact)
			}
			list = scrubbed
		}
		s.reply(req.ID, list)
	case "session.get":
		var p struct {
			ID                    string `json:"id"`
			IncludePersonalMemory bool   `json:"include_personal_memory"`
		}
		if !s.params(req, &p) {
			return
		}
		sess, err := s.store.Get(p.ID)
		if err != nil {
			s.replyError(req.ID, "no such session")
			return
		}
		if !p.IncludePersonalMemory {
			sess = scrubSessionForRPC(sess, security.NewRedactionSession())
		}
		s.reply(req.ID, sess)
	case "session.new":
		var p struct {
			Title   string `json:"title"`
			Project string `json:"project"`
		}
		if !s.params(req, &p) {
			return
		}
		sess, err := s.store.Create(p.Title, p.Project)
		if err != nil {
			s.replyError(req.ID, err.Error())
			return
		}
		wt := openWorktreesForSessionBase(s.cfg, p.Project, projectWorkDir(s.cfg, p.Project))
		if wt != nil {
			if path, err := wt.Ensure(s.baseContext(), sess.ID); err == nil {
				_ = s.store.SetWorktree(sess.ID, path, sessions.Branch(sess.ID))
				sess, _ = s.store.Get(sess.ID)
			}
		}
		s.reply(req.ID, sess)
	case "session.fork":
		var p struct {
			ID string `json:"id"`
			At int    `json:"at"`
		}
		if !s.params(req, &p) {
			return
		}
		parent, err := s.store.Get(p.ID)
		if err != nil {
			s.replyError(req.ID, "no such session")
			return
		}
		child, err := s.store.Fork(p.ID, p.At)
		if err != nil {
			s.replyError(req.ID, err.Error())
			return
		}
		if wt := openWorktreesForSession(s.cfg, parent); wt != nil {
			base := "HEAD"
			if parent.Branch != "" {
				base = parent.Branch
			}
			// Fork carries the parent's uncommitted work: an embedding client
			// forks to keep going, and it reads the files as they are.
			path, ferr := wt.Fork(s.baseContext(), parent.ID, child.ID, base)
			if path != "" {
				_ = s.store.SetWorktree(child.ID, path, sessions.Branch(child.ID))
				child, _ = s.store.Get(child.ID)
			}
			if ferr != nil {
				// stderr keeps the newline-delimited protocol on stdout clean.
				fmt.Fprintln(os.Stderr, i18n.Tf(i18n.Detect(), "repl.fork.incomplete", "err", ferr.Error()))
			}
		}
		s.reply(req.ID, child)
	case "convo.get":
		var p struct {
			IncludePersonalMemory bool `json:"include_personal_memory"`
		}
		if !s.params(req, &p) {
			return
		}
		turns := loadConvo()
		if !p.IncludePersonalMemory {
			turns = scrubConvoTurnsForRPC(turns, security.NewRedactionSession())
		}
		s.reply(req.ID, map[string]any{"turns": turns})
	case "ask":
		s.handleAsk(req)
	default:
		s.replyError(req.ID, "unknown method: "+req.Method)
	}
}

// params decodes the request's params into dst; a malformed params object is
// a protocol error, reported to the caller rather than silently defaulted.
func (s *rpcServer) params(req *rpcRequest, dst any) bool {
	if len(req.Params) == 0 {
		return true
	}
	if err := json.Unmarshal(req.Params, dst); err != nil {
		s.replyError(req.ID, "invalid params: "+err.Error())
		return false
	}
	return true
}

func (s *rpcServer) ensureEngine() (*askengine.Engine, error) {
	if s.engine != nil {
		return s.engine, nil
	}
	engine, err := askengine.New(s.baseContext(), s.cfg, askengine.Options{
		CardPath:   s.cardPath,
		MCPCommand: s.mcpCmd,
		ConfigPath: s.configPath,
		AsyncPeers: true,
	})
	if err != nil {
		return nil, err
	}
	s.engine = engine
	return engine, nil
}

// handleAsk runs one prompt, emitting stream events as they arrive and the
// converged result last. With session_id the exchange persists into that
// thread exactly like `panda session ask` (user turn first, outcome last —
// including the error side on failure).
func (s *rpcServer) handleAsk(req *rpcRequest) {
	var p struct {
		Prompt                string `json:"prompt"`
		SessionID             string `json:"session_id"`
		WorkDir               string `json:"work_dir"`
		Authorize             bool   `json:"authorize"`
		IncludePersonalMemory bool   `json:"include_personal_memory"`
	}
	if !s.params(req, &p) {
		return
	}
	if p.Prompt == "" {
		s.replyError(req.ID, "prompt must not be empty")
		return
	}
	if p.WorkDir != "" {
		if err := projectstore.ValidateWorkDir(p.WorkDir); err != nil {
			s.replyError(req.ID, err.Error())
			return
		}
	}
	engine, err := s.ensureEngine()
	if err != nil {
		s.replyError(req.ID, err.Error())
		return
	}
	ctx := s.baseContext()
	send := func(event string, data any) {
		s.event(req.ID, event, data)
	}

	var history []entry.Turn
	var sess *sessions.Session
	workDir := p.WorkDir
	if p.SessionID != "" {
		sess, err = s.store.Get(p.SessionID)
		if err != nil {
			s.replyError(req.ID, "no such session")
			return
		}
		sess, history = sessionHistory(ctx, s.store, sess, engine)
		if _, err := s.store.AppendTurn(sess.ID, sessions.Turn{Role: "user", Text: p.Prompt}); err != nil {
			s.replyError(req.ID, "save turn: "+err.Error())
			return
		}
		if workDir == "" {
			workDir = sess.Worktree
		}
	}
	if workDir == "" {
		workDir = engine.WorkPath()
	}
	// The engine is reused across requests: always (re)bind the project so a
	// bare ask after a project-bound one does not inherit the stale binding.
	if sess != nil && sess.Project != "" {
		engine.SetProject(sess.Project, workDir)
	} else {
		engine.SetProject("", "")
	}

	var redact *security.RedactionSession
	if !p.IncludePersonalMemory {
		redact = security.NewRedactionSession()
	}
	scrub := func(s string) string {
		if redact == nil || s == "" {
			return s
		}
		return redact.SanitizeOutbound(s)
	}
	cb := askengine.StreamCallbacks{
		OnDelta:     func(chunk string) { send("delta", map[string]string{"text": scrub(chunk)}) },
		OnReasoning: func(text string) { send("reasoning", map[string]string{"text": scrub(text)}) },
		OnStatus:    func(text string) { send("status", map[string]string{"text": scrub(text)}) },
	}
	// Carry the bound session's roster: a thread continued from an embedding
	// client must be bound by the same team pick the console and REPL honor.
	var agents []string
	if sess != nil {
		agents = sess.Team
	}
	out, err := engine.AskTurnsScoped(ctx, history, p.Prompt, askengine.AskScope{
		// External RPC embedders default to PersonalMemory=false per
		// security-brain-and-clients.md section 1.4 unless explicitly requested.
		PersonalMemory: p.IncludePersonalMemory,
		WorkDir:        workDir,
		SessionID:      sessID(sess),
		Agents:         agents,
		AmbientProject: true,
	}, p.Authorize, cb)
	if err == nil && out != nil && redact != nil {
		out.Answer = scrub(out.Answer)
		out.Stdout = scrub(out.Stdout)
		out.Stderr = scrub(out.Stderr)
		out.Report = scrub(out.Report)
		out.Note = scrub(out.Note)
		out.Question = scrub(out.Question)
		out.Warning = scrub(out.Warning)
	}
	if err != nil {
		safeErr := security.Redact(err.Error())
		if sess != nil {
			_, _ = s.store.AppendTurn(sess.ID, sessions.Turn{Role: "assistant", Text: "⚠ " + safeErr, Kind: "error"})
		}
		s.replyError(req.ID, safeErr)
		return
	}
	if sess != nil {
		turn := sessions.Turn{Role: "assistant", Kind: out.Kind, Text: convoSummaryOf(i18n.Detect(), out), Warning: out.Warning}
		switch out.Kind {
		case "task":
			turn.Ref = out.TaskID
		case "plan":
			turn.Ref = out.PlanID
		}
		_, _ = s.store.AppendTurn(sess.ID, turn)
	}
	s.reply(req.ID, out)
}

func sessID(sess *sessions.Session) string {
	if sess == nil {
		return ""
	}
	return sess.ID
}

func (s *rpcServer) reply(id json.RawMessage, result any) {
	s.write(map[string]any{"id": id, "result": result})
}

func (s *rpcServer) replyError(id json.RawMessage, msg string) {
	s.write(map[string]any{"id": id, "error": map[string]string{"message": security.Redact(msg)}})
}

func (s *rpcServer) event(id json.RawMessage, name string, data any) {
	s.write(map[string]any{"id": id, "event": name, "data": data})
}

func (s *rpcServer) write(v any) {
	data, err := json.Marshal(v)
	if err != nil {
		return
	}
	_, _ = s.out.Write(data)
	_ = s.out.WriteByte('\n')
	_ = s.out.Flush()
}
