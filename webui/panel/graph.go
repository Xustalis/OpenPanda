// SPDX-License-Identifier: AGPL-3.0-or-later

package panel

import (
	"bufio"
	"fmt"
	"hash/fnv"
	"io"
	"io/fs"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/Xustalis/OpenPanda/internal/config"
	"github.com/Xustalis/OpenPanda/internal/memory"
)

// GET /api/memory/graph projects admitted, retained long-term facts. Daily
// logs, task summaries, skill descriptions and dream boilerplate never create
// knowledge nodes. Stable attribute IDs survive value changes, so a corrected
// name/preference updates its node instead of leaving a contradictory one.

// graphNodeJSON / graphEdgeJSON are the wire shapes of the graph response.
type graphNodeJSON struct {
	ID   string `json:"id"`
	Kind string `json:"kind"` // core | topic | project | entity
	// Layer separates provenance from knowledge: "file" nodes are the memory
	// surfaces themselves, "entity" nodes are retained durable assertions.
	Layer    string `json:"layer"`
	Label    string `json:"label"`
	Category string `json:"category,omitempty"`
	Key      string `json:"key,omitempty"`
	// Chars is the surface size — the view scales the node with it.
	Chars int `json:"chars,omitempty"`
	// Entries is the §-entry count on entry-shaped surfaces (user/memory,
	// topics, projects). DREAMS.md is prose and leaves it unset.
	Entries int `json:"entries,omitempty"`
	// Files is the daily-log count on the aggregated diary node.
	Files int `json:"files,omitempty"`
	// Status carries skill approval state (pending skills render dimmed).
	Status string `json:"status,omitempty"`
	// Weight is the number of retained facts or receipts on a surface.
	Weight int `json:"weight,omitempty"`
	// FirstSeen/LastSeen are YYYY-MM-DD dates the data honestly carries
	// (diary filenames, DREAMS.md sections, file mtimes, per-day entity
	// sightings). Empty when the surface has no dated evidence; the timeline
	// then treats the node as always visible.
	FirstSeen string `json:"first_seen,omitempty"`
	LastSeen  string `json:"last_seen,omitempty"`
	// Evidence carries the literal assertion shown in the detail card.
	Evidence []string `json:"evidence,omitempty"`
}

type graphEdgeJSON struct {
	From string `json:"from"`
	To   string `json:"to"`
	Kind string `json:"kind"` // promotion | reference | mention | co
	// Weight is the evidence count behind the edge — retained diary promotion
	// receipts, name mentions in the source, occurrences of an
	// entity in a surface, or lines two entities share — so the view can
	// render stronger links heavier. Capped, never zero.
	Weight int `json:"weight,omitempty"`
}

// graphMetaJSON tells the client how much of the knowledge layer it is looking
// at. EntitiesTotal counts every distinct fact the surfaces retain, EntitiesShown
// the fact nodes actually in the response, and EntityLimit the cap this request
// was served under (after defaulting and clamping). Shown < Total means the
// view is truncated and a larger ?entities= would reveal more. Older clients
// that only read nodes/edges ignore it.
type graphMetaJSON struct {
	EntityMax     int `json:"entity_max"`
	EntitiesTotal int `json:"entities_total"`
	EntitiesShown int `json:"entities_shown"`
	EntityLimit   int `json:"entity_limit"`
}

// Knowledge-layer caps keep the initial fact view readable and bound payloads.
const (
	entityCapDefault = 20  // default entity nodes — a readable first view
	entityCap        = 120 // hard ceiling, reachable with ?entities=120
)

// getMemoryGraph serves GET /api/memory/graph. Every source is optional — a
// fresh node returns a sparse graph, never an error.
func (h *handler) getMemoryGraph(w http.ResponseWriter, r *http.Request) {
	if h.cfg == nil {
		writeErr(w, http.StatusServiceUnavailable, errNoMemoryConfig)
		return
	}
	var root string
	h.readCfg(func(c *config.Config) { root = c.Storage.MemoryPath })
	projectsRoot := ""
	if h.projects != nil {
		projectsRoot = h.projects.Root()
	}
	entityLimit := entityCapDefault
	if n, err := strconv.Atoi(r.URL.Query().Get("entities")); err == nil && n > 0 {
		entityLimit = min(n, entityCap)
	}
	includeCo := r.URL.Query().Get("co") == "1"
	var curatedEntries []memory.Entry
	if h.db != nil {
		if entries, cerr := memory.NewLongTermStore(h.db).ListEntries(r.Context(), memory.EntryFilter{Limit: 200}); cerr == nil {
			for _, e := range entries {
				if e.Visibility != memory.VisibilityPrivate {
					curatedEntries = append(curatedEntries, e)
				}
			}
		}
	}
	// Query options and curated Vault entry fingerprints remain in the ETag.
	etag := memoryGraphETagWithEntries(entityLimit, includeCo, curatedEntries, root, projectsRoot)
	w.Header().Set("ETag", etag)
	w.Header().Set("Cache-Control", "no-cache")
	if r.Header.Get("If-None-Match") == etag {
		w.WriteHeader(http.StatusNotModified)
		return
	}
	nodes := []graphNodeJSON{}
	edges := []graphEdgeJSON{}
	var retained []string
	var personalIDs []string
	retainedBySurface := map[string][]string{}
	contents := map[string]string{}
	var sourceErr error
	readContent := func(path string) string {
		if content, ok := contents[path]; ok {
			return content
		}
		content, _, err := readEditableMemory(path)
		if err != nil && sourceErr == nil {
			sourceErr = err
		}
		contents[path] = content
		return content
	}
	seenPersonal := map[string]bool{}
	preferred := map[string]string{}
	for _, source := range []struct{ id, path, target string }{{"core:user", memory.UserPath(root), "user"}, {"core:memory", memory.MemoryPath(root), "memory"}} {
		for _, fact := range memory.Facts(memory.ParseMem([]byte(readContent(source.path))), source.target) {
			if fact.Target() == source.target {
				preferred[fact.ID()] = source.id
			}
		}
	}
	// A surface's facts are collected first and given fact nodes afterwards, so
	// the entity cap can be shared out. Emitting them as they are read let the
	// first surface with many facts (MEMORY.md) use up the whole allowance and
	// leave every later topic and project as a bare dot with no children.
	type graphFactItem struct {
		id          string
		label       string
		category    string
		key         string
		day         string
		projectKeys []string
	}
	type surfaceFacts struct {
		id    string
		day   string
		items []graphFactItem
	}
	var surfaces []surfaceFacts
	surfaceIndex := map[string]int{}
	nodeIndex := map[string]int{}
	seenContentBySurface := map[string]map[string]bool{}
	markContent := func(surfaceID, text string) bool {
		norm := strings.ToLower(strings.TrimSpace(text))
		if norm == "" {
			return false
		}
		if seenContentBySurface[surfaceID] == nil {
			seenContentBySurface[surfaceID] = map[string]bool{}
		}
		if seenContentBySurface[surfaceID][norm] {
			return false
		}
		seenContentBySurface[surfaceID][norm] = true
		return true
	}
	addSurface := func(id, kind, label, path, target string) {
		if r.Context().Err() != nil {
			return
		}
		content := readContent(path)
		facts := memory.Facts(memory.ParseMem([]byte(content)), target)
		if target != "project" {
			unique := facts[:0]
			for _, fact := range facts {
				if !seenPersonal[fact.ID()] && (preferred[fact.ID()] == "" || preferred[fact.ID()] == id) {
					seenPersonal[fact.ID()] = true
					unique = append(unique, fact)
				}
			}
			facts = unique
		}
		if len(facts) == 0 {
			return
		}
		day := fileDate(path)
		chars := 0
		items := make([]graphFactItem, 0, len(facts))
		for _, f := range facts {
			chars += len([]rune(f.Text))
			markContent(id, f.Text)
			items = append(items, graphFactItem{
				id:       "entity:" + id + ":" + f.ID(),
				label:    f.Text,
				category: f.Category,
				key:      f.Key,
				day:      day,
			})
		}
		nodeIndex[id] = len(nodes)
		nodes = append(nodes, graphNodeJSON{ID: id, Kind: kind, Layer: "file", Label: label, Chars: chars, Entries: len(facts), Weight: len(facts), LastSeen: day})
		if kind != "project" {
			personalIDs = append(personalIDs, id)
			for _, fact := range facts {
				variants := []string{fact.Entry(), fact.Text, fact.Entry() + " " + memory.PromotionSourceTag, fact.Text + " " + memory.PromotionSourceTag}
				retained = append(retained, variants...)
				retainedBySurface[id] = append(retainedBySurface[id], variants...)
			}
		}
		surfaceIndex[id] = len(surfaces)
		surfaces = append(surfaces, surfaceFacts{id: id, day: day, items: items})
	}
	addSurface("core:user", "core", "USER.md", memory.UserPath(root), "user")
	addSurface("core:memory", "core", "MEMORY.md", memory.MemoryPath(root), "memory")
	hermes := h.memoryHermes()
	names, err := hermes.ListTopics()
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err)
		return
	}
	for _, name := range names {
		path, _ := hermes.TopicPath(name)
		addSurface("topic:"+name, "topic", name, path, "memory")
	}
	if h.projects != nil {
		names, err := h.projects.List()
		if err != nil {
			writeErr(w, http.StatusInternalServerError, err)
			return
		}
		for _, name := range names {
			path, err := h.projects.Path(name)
			if err != nil {
				continue
			}
			addSurface("project:"+name, "project", name, path, "project")
		}
	}
	// Project active non-private curated Vault entries (memory_entries) into
	// the graph grouped by subject (user, self, world, project:<id>) so entries
	// stored exclusively in Vault tiers are never invisible to the graph.
	for _, e := range curatedEntries {
		if e.Visibility == memory.VisibilityPrivate {
			continue
		}
		surfID, surfKind, surfLabel := graphSurfaceForSubject(e.Subject)
		if !markContent(surfID, e.Content) {
			continue
		}
		day := ""
		if e.UpdatedAt > 0 {
			day = time.Unix(e.UpdatedAt, 0).Format(dateLayout)
		}
		entryChars := len([]rune(e.Content))
		if idx, exists := nodeIndex[surfID]; exists {
			nodes[idx].Chars += entryChars
			nodes[idx].Entries++
			nodes[idx].Weight++
			nodes[idx].LastSeen = maxDay(nodes[idx].LastSeen, day)
		} else {
			nodeIndex[surfID] = len(nodes)
			nodes = append(nodes, graphNodeJSON{
				ID: surfID, Kind: surfKind, Layer: "file", Label: surfLabel,
				Chars: entryChars, Entries: 1, Weight: 1, LastSeen: day,
			})
		}
		sIdx, exists := surfaceIndex[surfID]
		if !exists {
			sIdx = len(surfaces)
			surfaceIndex[surfID] = sIdx
			surfaces = append(surfaces, surfaceFacts{id: surfID, day: day})
		}
		key := e.AttrKey
		if key == "" {
			key = e.EntryID
		}
		surfaces[sIdx].items = append(surfaces[sIdx].items, graphFactItem{
			id:          "entity:" + surfID + ":entry:" + e.EntryID,
			label:       e.Content,
			category:    e.Category,
			key:         key,
			day:         day,
			projectKeys: e.ProjectKeys,
		})
	}
	if sourceErr != nil {
		writeErr(w, http.StatusInternalServerError, sourceErr)
		return
	}
	// Share the cap round-robin: every surface gets one fact before any gets a
	// second, and each surface keeps its own order, so the same files always
	// yield the same picture. A surface with fewer facts than its turn simply
	// drops out and the remaining ones absorb the slack.
	entitiesTotal := 0
	for _, sf := range surfaces {
		entitiesTotal += len(sf.items)
	}
	shown := make([]int, len(surfaces))
	for granted := 0; granted < entityLimit; {
		progressed := false
		for i, sf := range surfaces {
			if granted >= entityLimit {
				break
			}
			if shown[i] < len(sf.items) {
				shown[i]++
				granted++
				progressed = true
			}
		}
		if !progressed {
			break
		}
	}
	entitiesShown := 0
	type shownNodeMeta struct {
		id          string
		surfaceID   string
		category    string
		projectKeys []string
	}
	var shownMeta []shownNodeMeta
	seenEdges := map[string]bool{}
	addEdge := func(from, to, kind string, weight int) {
		key := from + "\x00" + to + "\x00" + kind
		if seenEdges[key] || weight <= 0 {
			return
		}
		seenEdges[key] = true
		edges = append(edges, graphEdgeJSON{From: from, To: to, Kind: kind, Weight: min(weight, edgeWeightCap)})
	}
	for i, sf := range surfaces {
		for _, item := range sf.items[:shown[i]] {
			day := item.day
			if day == "" {
				day = sf.day
			}
			nodes = append(nodes, graphNodeJSON{ID: item.id, Kind: "entity", Layer: "entity", Label: item.label, Category: item.category, Key: item.key, Weight: 1, LastSeen: day, Evidence: []string{item.label}})
			addEdge(sf.id, item.id, "mention", 1)
			for _, pk := range item.projectKeys {
				target := "project:" + strings.TrimSpace(pk)
				if pk == "" || target == sf.id {
					continue
				}
				if _, ok := nodeIndex[target]; ok {
					addEdge(item.id, target, "reference", 1)
				}
			}
			shownMeta = append(shownMeta, shownNodeMeta{id: item.id, surfaceID: sf.id, category: strings.ToLower(strings.TrimSpace(item.category)), projectKeys: item.projectKeys})
			entitiesShown++
		}
	}
	if includeCo {
		byCluster := map[string][]string{}
		for _, sm := range shownMeta {
			for _, pk := range sm.projectKeys {
				pk = strings.ToLower(strings.TrimSpace(pk))
				if pk != "" {
					byCluster["proj:"+pk] = append(byCluster["proj:"+pk], sm.id)
				}
			}
			if sm.category != "" && strings.HasPrefix(sm.id, "entity:") && strings.Contains(sm.id, ":entry:") {
				byCluster["cat:"+sm.category] = append(byCluster["cat:"+sm.category], sm.id)
			}
		}
		clusterKeys := make([]string, 0, len(byCluster))
		for k := range byCluster {
			clusterKeys = append(clusterKeys, k)
		}
		sort.Strings(clusterKeys)
		for _, k := range clusterKeys {
			ids := byCluster[k]
			sort.Strings(ids)
			for i := 0; i < len(ids); i++ {
				for j := i + 1; j < len(ids) && j <= i+3; j++ {
					addEdge(ids[i], ids[j], "co", 1)
				}
			}
		}
	}
	// A diary is a provenance node only when a receipt still points to an
	// admitted fact. No daily/skill/report content participates in the graph.
	diaryPath := dreamsDiaryPath(root)
	if diary, err := os.Open(diaryPath); err == nil {
		matched, first, last, scanErr := dreamPromotionMatches(diary, string((memory.MemFile{Entries: retained}).Bytes()))
		_ = diary.Close()
		if scanErr == nil && len(matched) > 0 {
			nodes = append(nodes, graphNodeJSON{ID: "core:dreams", Kind: "core", Layer: "file", Label: "DREAMS.md", Weight: len(matched), FirstSeen: first, LastSeen: last})
			for _, id := range personalIDs {
				entries := retainedBySurface[id]
				seen := map[string]bool{}
				n := 0
				for _, entry := range memory.ParseMem((memory.MemFile{Entries: entries}).Bytes()).Entries {
					if matched[entry] && !seen[entry] {
						seen[entry] = true
						n++
					}
				}
				if n > 0 {
					edges = append(edges, graphEdgeJSON{From: "core:dreams", To: id, Kind: "promotion", Weight: min(n, edgeWeightCap)})
				}
			}
		}
	}
	if r.Context().Err() != nil {
		return
	}
	sort.Slice(edges, func(i, j int) bool {
		if edges[i].From != edges[j].From {
			return edges[i].From < edges[j].From
		}
		return edges[i].To < edges[j].To
	})
	writeJSON(w, map[string]any{
		"nodes": nodes,
		"edges": edges,
		"meta":  graphMetaJSON{EntityMax: entityCap, EntitiesTotal: entitiesTotal, EntitiesShown: entitiesShown, EntityLimit: entityLimit},
	})
}

// dreamPromotionCount is a convenience wrapper for small, in-memory receipts.
func dreamPromotionCount(diary, memoryContent string) int {
	n, _, _, _ := dreamPromotionEvidence(strings.NewReader(diary), memoryContent)
	return n
}

// dreamPromotionEvidence scans every dated receipt without loading the entire
// DREAMS.md into memory. Only unique, currently retained long-term entries
// count; neither a free-form marker nor an old promotion later forgotten does.
func dreamPromotionEvidence(diary io.Reader, memoryContent string) (count int, first, last string, err error) {
	seen, first, last, err := dreamPromotionMatches(diary, memoryContent)
	return len(seen), first, last, err
}

func dreamPromotionMatches(diary io.Reader, memoryContent string) (seen map[string]bool, first, last string, err error) {
	entries := map[string]bool{}
	for _, entry := range memory.ParseMem([]byte(memoryContent)).Entries {
		entries[entry] = true
	}
	seen = map[string]bool{}
	promotedSection := false
	scan := bufio.NewScanner(diary)
	scan.Buffer(make([]byte, 64<<10), maxDreamsEdit+1)
	for scan.Scan() {
		line := scan.Text()
		if strings.HasPrefix(line, "## ") {
			promotedSection = false
			if day := strings.TrimSpace(strings.TrimPrefix(line, "## ")); isDayName(day) {
				first, last = minDay(first, day), maxDay(last, day)
			}
		}
		if strings.HasPrefix(line, "- Promoted to long-term memory / ") {
			promotedSection = true
			continue
		}
		if strings.HasPrefix(line, "- ") {
			promotedSection = false
		}
		if promotedSection && strings.HasPrefix(line, "  - ") {
			entry := strings.TrimSpace(strings.TrimPrefix(line, "  - "))
			if entries[entry] && !seen[entry] {
				seen[entry] = true
			}
		}
	}
	return seen, first, last, scan.Err()
}

// edgeWeightCap bounds the evidence count riding on one edge — plenty to tell
// a stray mention from a recurring one without long scans.
const edgeWeightCap = 50

// dreamsDiaryPath returns the single authoritative DREAMS.md path shared by
// the graph, memory viewer, and memory editor. A zero-byte vault file falls
// back to a non-empty legacy file next to USER.md so read/write versions never
// split-brain into a 409 Conflict.
func dreamsDiaryPath(root string) string {
	vault := filepath.Join(filepath.Dir(root), "vault", "DREAMS.md")
	legacy := filepath.Join(root, "DREAMS.md")
	if info, err := os.Stat(vault); err == nil && info.Size() > 0 {
		return vault
	}
	if info, err := os.Stat(legacy); err == nil && info.Size() > 0 {
		return legacy
	}
	return vault
}

// memoryGraphETag fingerprints the graph's source files before any parsing
// happens. Every writer in this package replaces files atomically, so a
// content change always moves mtime or size. The query options join the
// fingerprint because they change the response body.
//
// Two exclusions keep it stable without letting it go stale. Directories are
// left out entirely: a directory's mtime moves when one of its children is
// added or removed, and the platforms disagree about when that lands — NTFS
// applies it synchronously, APFS may defer it — so the same tree hashed two
// ways on Windows and one way on macOS. That is how
// TestMemoryGraphDefaultViewAndETag failed on the Windows runner
// ("conditional request status = 200, want 304") while passing locally. Entries
// that are not .md keep their path and type but no timestamp: the graph never
// reads them, yet a file planted where a reader expects a directory is a read
// error, and a 304 minted from before that break would certify a body the node
// can no longer produce. An added or removed .md still moves the hash because
// its own full line appears or disappears.
func graphSurfaceForSubject(subject string) (id, kind, label string) {
	sub := strings.TrimSpace(subject)
	switch {
	case sub == "" || sub == "user":
		return "core:user", "core", "USER.md"
	case sub == "self":
		return "core:self", "core", "SOUL.md"
	case sub == "world":
		return "core:world", "core", "WORLD.md"
	case strings.HasPrefix(sub, "project:"):
		name := strings.TrimSpace(strings.TrimPrefix(sub, "project:"))
		if name == "" {
			return "core:world", "core", "WORLD.md"
		}
		return "project:" + name, "project", name
	default:
		return "core:" + sub, "core", sub
	}
}

func memoryGraphETag(entityLimit int, includeCo bool, roots ...string) string {
	return memoryGraphETagWithEntries(entityLimit, includeCo, nil, roots...)
}

func memoryGraphETagWithEntries(entityLimit int, includeCo bool, entries []memory.Entry, roots ...string) string {
	h := fnv.New64a()
	fmt.Fprintf(h, "facts-v2;entities=%d;co=%t;", entityLimit, includeCo)
	for _, e := range entries {
		fmt.Fprintf(h, "entry:%s|%d|%s|%s;", e.EntryID, e.UpdatedAt, e.Visibility, e.ContentSHA256)
	}
	for rootIndex, root := range roots {
		if root == "" {
			continue
		}
		if info, err := os.Lstat(root); err != nil {
			fmt.Fprintf(h, "root:%s|%v;", root, err)
		} else {
			fmt.Fprintf(h, "root:%s|%s;", root, info.Mode().Type())
		}
		if rootIndex == 0 {
			for _, name := range []string{"USER.md", "MEMORY.md", "DREAMS.md", "topics"} {
				path := filepath.Join(root, name)
				info, err := os.Lstat(path)
				if err != nil {
					fmt.Fprintf(h, "surface:%s|%v;", path, err)
					continue
				}
				fmt.Fprintf(h, "surface:%s|%s;", path, info.Mode().Type())
			}
			diaryPath := dreamsDiaryPath(root)
			if diaryPath != filepath.Join(root, "DREAMS.md") {
				if fi, err := os.Stat(diaryPath); err == nil {
					fmt.Fprintf(h, "diary:%s|%s|%o|%d|%d;", diaryPath, fi.Mode().Type(), fi.Mode().Perm(), fi.ModTime().UnixNano(), fi.Size())
				} else {
					fmt.Fprintf(h, "diary:%s|%v;", diaryPath, err)
				}
			}
		}
		_ = filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
			if err != nil {
				fmt.Fprintf(h, "error:%s|%v;", path, err)
				return nil
			}
			rel, relErr := filepath.Rel(root, path)
			if relErr != nil {
				return relErr
			}
			parts := strings.Split(filepath.ToSlash(rel), "/")
			if d.IsDir() {
				if rel == "." {
					return nil
				}
				if rootIndex == 0 && rel == "topics" {
					return nil
				}
				if rootIndex > 0 && len(parts) == 1 {
					return nil
				}
				return filepath.SkipDir
			}
			relevant := (rootIndex == 0 && (rel == "USER.md" || rel == "MEMORY.md" || rel == "DREAMS.md" || (len(parts) == 2 && parts[0] == "topics" && strings.HasSuffix(parts[1], ".md")))) || (rootIndex > 0 && len(parts) == 2 && parts[1] == "MEMORY.md")
			if !relevant {
				return nil
			}
			if !strings.HasSuffix(d.Name(), ".md") {
				// The graph does not read this entry, but its presence still
				// describes the response: a plain file planted where a reader
				// expects a directory is a read error, and a 304 minted from
				// before that break would certify a body the node can no longer
				// produce. Name and type only — no timestamp, which is the part
				// that moves for reasons neither reader nor writer caused.
				fmt.Fprintf(h, "%s|%s;", path, d.Type())
				return nil
			}
			fi, err := d.Info()
			if err != nil {
				fmt.Fprintf(h, "stat:%s|%v;", path, err)
				return nil
			}
			fmt.Fprintf(h, "%s|%s|%o|%d|%d;", path, fi.Mode().Type(), fi.Mode().Perm(), fi.ModTime().UnixNano(), fi.Size())
			return nil
		})
	}
	return `"` + strconv.FormatUint(h.Sum64(), 16) + `"`
}

// dateLayout is the wire format of the graph's dated evidence.
const dateLayout = "2006-01-02"

// fileDate returns the file's mtime as a date; "" when unreadable.
func fileDate(path string) string {
	fi, err := os.Stat(path)
	if err != nil {
		return ""
	}
	return fi.ModTime().Format(dateLayout)
}

// isDayName reports whether a daily-file stem is a valid YYYY-MM-DD date.
func isDayName(name string) bool {
	_, err := time.Parse(dateLayout, name)
	return err == nil
}

// minDay/maxDay fold ISO dates; "" (no evidence) always loses.
func minDay(a, b string) string {
	if a == "" || (b != "" && b < a) {
		return b
	}
	return a
}

func maxDay(a, b string) string {
	if a == "" || b > a {
		return b
	}
	return a
}
