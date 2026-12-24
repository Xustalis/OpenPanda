// SPDX-License-Identifier: AGPL-3.0-or-later

package work

import (
	"encoding/json"
	"fmt"
	"io/fs"
	"math"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/Xustalis/OpenPanda/internal/security"
)

const organizeReceiptFilename = "OPENPANDA_ORGANIZE_RECEIPT.json"

// TableAnalyzeOptions configures real zero-CGO analytics over a local CSV/TSV/XLSX table.
type TableAnalyzeOptions struct {
	SheetName      string `json:"sheet_name,omitempty"`
	FilterColumn   string `json:"filter_column,omitempty"`
	FilterContains string `json:"filter_contains,omitempty"`
	GroupBy        string `json:"group_by,omitempty"`
	ValueColumn    string `json:"value_column,omitempty"`
	SampleLimit    int    `json:"sample_limit,omitempty"`
}

// ColumnStats summarizes one column with exact Go numeric aggregates.
type ColumnStats struct {
	Name          string   `json:"name"`
	NonEmptyCount int      `json:"non_empty_count"`
	UniqueCount   int      `json:"unique_count"`
	NumericCount  int      `json:"numeric_count"`
	Sum           *float64 `json:"sum,omitempty"`
	Average       *float64 `json:"average,omitempty"`
	Min           *float64 `json:"min,omitempty"`
	Max           *float64 `json:"max,omitempty"`
}

// GroupStat summarizes one group-by bucket with exact counts and numeric totals.
type GroupStat struct {
	Key   string   `json:"key"`
	Count int      `json:"count"`
	Sum   *float64 `json:"sum,omitempty"`
	Avg   *float64 `json:"avg,omitempty"`
	Min   *float64 `json:"min,omitempty"`
	Max   *float64 `json:"max,omitempty"`
}

// TableAnalysisReport is the structured result of AnalyzeTableFile.
type TableAnalysisReport struct {
	Path            string        `json:"path"`
	SheetName       string        `json:"sheet_name"`
	AvailableSheets []string      `json:"available_sheets,omitempty"`
	Headers         []string      `json:"headers"`
	TotalRows       int           `json:"total_rows"`
	FilteredRows    int           `json:"filtered_rows"`
	Columns         []ColumnStats `json:"columns"`
	Groups          []GroupStat   `json:"groups,omitempty"`
	SampleRows      [][]string    `json:"sample_rows,omitempty"`
}

// AnalyzeTableFile reads a local CSV, TSV, or XLSX file and computes exact
// per-column statistics, optional row filtering, and optional group-by sums/averages.
func AnalyzeTableFile(path string, opts TableAnalyzeOptions) (TableAnalysisReport, error) {
	doc, err := ReadDocument(path, 200000)
	if err != nil {
		return TableAnalysisReport{}, err
	}
	if doc.Sensitivity == security.SensitivityS0 {
		return TableAnalysisReport{}, security.ErrS0Blocked
	}
	if len(doc.Tables) == 0 {
		return TableAnalysisReport{}, fmt.Errorf("work/workbench: no tabular sheets found in %s", filepath.Base(path))
	}

	var avail []string
	selected := doc.Tables[0]
	for _, t := range doc.Tables {
		avail = append(avail, t.Name)
		if opts.SheetName != "" && strings.EqualFold(strings.TrimSpace(t.Name), strings.TrimSpace(opts.SheetName)) {
			selected = t
		}
	}

	colIdx := make(map[string]int, len(selected.Headers))
	for i, h := range selected.Headers {
		colIdx[strings.ToLower(strings.TrimSpace(h))] = i
	}
	findCol := func(name string) int {
		if strings.TrimSpace(name) == "" {
			return -1
		}
		if idx, ok := colIdx[strings.ToLower(strings.TrimSpace(name))]; ok {
			return idx
		}
		return -1
	}

	// Optional row filter.
	filterCol := findCol(opts.FilterColumn)
	filterNeedle := strings.ToLower(strings.TrimSpace(opts.FilterContains))
	rows := selected.Rows
	if filterCol >= 0 && filterNeedle != "" {
		var kept [][]string
		for _, r := range selected.Rows {
			if filterCol < len(r) && strings.Contains(strings.ToLower(r[filterCol]), filterNeedle) {
				kept = append(kept, r)
			}
		}
		rows = kept
	}

	// Per-column exact statistics.
	cols := make([]ColumnStats, len(selected.Headers))
	for ci, h := range selected.Headers {
		uniq := make(map[string]struct{})
		nonEmpty := 0
		numCount := 0
		sum := 0.0
		minVal := math.Inf(1)
		maxVal := math.Inf(-1)

		for _, r := range rows {
			if ci >= len(r) {
				continue
			}
			val := strings.TrimSpace(r[ci])
			if val == "" {
				continue
			}
			nonEmpty++
			uniq[val] = struct{}{}
			if f, ok := parseLooseNumber(val); ok {
				numCount++
				sum += f
				if f < minVal {
					minVal = f
				}
				if f > maxVal {
					maxVal = f
				}
			}
		}
		cs := ColumnStats{
			Name:          h,
			NonEmptyCount: nonEmpty,
			UniqueCount:   len(uniq),
			NumericCount:  numCount,
		}
		if numCount > 0 {
			s := round4(sum)
			a := round4(sum / float64(numCount))
			mn := round4(minVal)
			mx := round4(maxVal)
			cs.Sum = &s
			cs.Average = &a
			cs.Min = &mn
			cs.Max = &mx
		}
		cols[ci] = cs
	}

	// Optional group-by aggregation.
	var groups []GroupStat
	if gCol := findCol(opts.GroupBy); gCol >= 0 {
		vCol := findCol(opts.ValueColumn)
		type acc struct {
			count    int
			numCount int
			sum      float64
			min      float64
			max      float64
		}
		byKey := make(map[string]*acc)
		for _, r := range rows {
			key := "(empty)"
			if gCol < len(r) && strings.TrimSpace(r[gCol]) != "" {
				key = strings.TrimSpace(r[gCol])
			}
			st, ok := byKey[key]
			if !ok {
				st = &acc{min: math.Inf(1), max: math.Inf(-1)}
				byKey[key] = st
			}
			st.count++
			if vCol >= 0 && vCol < len(r) {
				if f, ok := parseLooseNumber(r[vCol]); ok {
					st.numCount++
					st.sum += f
					if f < st.min {
						st.min = f
					}
					if f > st.max {
						st.max = f
					}
				}
			}
		}
		for k, st := range byKey {
			gs := GroupStat{Key: k, Count: st.count}
			if st.numCount > 0 {
				s := round4(st.sum)
				a := round4(st.sum / float64(st.numCount))
				mn := round4(st.min)
				mx := round4(st.max)
				gs.Sum = &s
				gs.Avg = &a
				gs.Min = &mn
				gs.Max = &mx
			}
			groups = append(groups, gs)
		}
		sort.Slice(groups, func(i, j int) bool {
			if groups[i].Sum != nil && groups[j].Sum != nil && *groups[i].Sum != *groups[j].Sum {
				return *groups[i].Sum > *groups[j].Sum
			}
			if groups[i].Count != groups[j].Count {
				return groups[i].Count > groups[j].Count
			}
			return groups[i].Key < groups[j].Key
		})
	}

	sampleLimit := opts.SampleLimit
	if sampleLimit <= 0 {
		sampleLimit = 10
	}
	samples := rows
	if len(samples) > sampleLimit {
		samples = samples[:sampleLimit]
	}

	return TableAnalysisReport{
		Path:            path,
		SheetName:       selected.Name,
		AvailableSheets: avail,
		Headers:         selected.Headers,
		TotalRows:       len(selected.Rows),
		FilteredRows:    len(rows),
		Columns:         cols,
		Groups:          groups,
		SampleRows:      samples,
	}, nil
}

func parseLooseNumber(raw string) (float64, bool) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return 0, false
	}
	s = strings.TrimLeft(s, "$¥€£￥+")
	s = strings.ReplaceAll(s, ",", "")
	s = strings.TrimSuffix(s, "%")
	s = strings.TrimSpace(s)
	f, err := strconv.ParseFloat(s, 64)
	if err != nil || math.IsNaN(f) || math.IsInf(f, 0) {
		return 0, false
	}
	return f, true
}

func round4(v float64) float64 {
	return math.Round(v*10000) / 10000
}

// --- Universal Local Document Search ---

// DocSearchHit represents one matching document found under a workspace root.
type DocSearchHit struct {
	Path    string `json:"path"`
	Format  string `json:"format"`
	Matches int    `json:"matches"`
	Excerpt string `json:"excerpt"`
}

// SearchWorkspaceDocuments searches across local Markdown, text, code, CSV,
// HTML, PDF, and Office (.docx/.xlsx/.pptx) documents inside rootDir while
// skipping hidden folders, symlinks, and S0-secret files.
func SearchWorkspaceDocuments(rootDir, query string, maxHits int) ([]DocSearchHit, error) {
	if maxHits <= 0 {
		maxHits = 15
	}
	terms := strings.Fields(strings.ToLower(strings.TrimSpace(query)))
	if len(terms) == 0 {
		return nil, fmt.Errorf("work/workbench: search query is required")
	}
	searchable := map[string]bool{
		".md": true, ".txt": true, ".docx": true, ".xlsx": true, ".pptx": true,
		".pdf": true, ".csv": true, ".tsv": true, ".html": true, ".htm": true,
		".ics": true, ".go": true, ".ts": true, ".tsx": true, ".py": true,
		".yaml": true, ".yml": true, ".json": true,
	}

	var hits []DocSearchHit
	scanned := 0
	err := filepath.WalkDir(rootDir, func(path string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return nil
		}
		if d.IsDir() {
			base := d.Name()
			if path != rootDir && (strings.HasPrefix(base, ".") || base == "node_modules" || base == "vendor") {
				return filepath.SkipDir
			}
			return nil
		}
		if d.Type()&fs.ModeSymlink != 0 {
			return nil
		}
		if scanned >= 400 {
			return fs.SkipAll
		}
		if !searchable[strings.ToLower(filepath.Ext(path))] {
			return nil
		}
		scanned++
		doc, derr := ReadDocument(path, 16000)
		if derr != nil || doc.Sensitivity == security.SensitivityS0 {
			return nil
		}
		low := strings.ToLower(doc.Title + "\n" + doc.Text)
		matchCount := 0
		firstPos := -1
		for _, term := range terms {
			c := strings.Count(low, term)
			if c == 0 {
				return nil // all terms must match
			}
			matchCount += c
			if pos := strings.Index(strings.ToLower(doc.Text), term); pos >= 0 && (firstPos < 0 || pos < firstPos) {
				firstPos = pos
			}
		}
		excerpt := extractExcerptAround(doc.Text, firstPos, 220)
		hits = append(hits, DocSearchHit{
			Path:    path,
			Format:  doc.Format,
			Matches: matchCount,
			Excerpt: excerpt,
		})
		return nil
	})
	if err != nil {
		return nil, err
	}
	sort.Slice(hits, func(i, j int) bool {
		if hits[i].Matches != hits[j].Matches {
			return hits[i].Matches > hits[j].Matches
		}
		return hits[i].Path < hits[j].Path
	})
	if len(hits) > maxHits {
		hits = hits[:maxHits]
	}
	return hits, nil
}

func extractExcerptAround(text string, bytePos int, maxRunes int) string {
	if bytePos < 0 || bytePos >= len(text) {
		r := []rune(strings.Join(strings.Fields(text), " "))
		if len(r) > maxRunes {
			return string(r[:maxRunes]) + "..."
		}
		return string(r)
	}
	start := bytePos - 80
	if start < 0 {
		start = 0
	}
	for start > 0 && (text[start]&0xC0) == 0x80 {
		start--
	}
	sub := strings.Join(strings.Fields(text[start:]), " ")
	r := []rune(sub)
	if len(r) > maxRunes {
		return string(r[:maxRunes]) + "..."
	}
	return string(r)
}

// --- Reversible Safe Directory Organizer ---

// OrganizeMove describes one planned or executed top-level file move.
type OrganizeMove struct {
	From     string `json:"from"`
	To       string `json:"to"`
	Category string `json:"category"`
}

// OrganizePlan previews how files in Dir would be organized before touching disk.
type OrganizePlan struct {
	Dir   string         `json:"dir"`
	Moves []OrganizeMove `json:"moves"`
}

// OrganizeReceipt is persisted inside Dir so UndoOrganizeDir can cleanly reverse every move.
type OrganizeReceipt struct {
	Dir       string         `json:"dir"`
	AppliedAt string         `json:"applied_at"`
	Moves     []OrganizeMove `json:"moves"`
}

// PlanOrganizeDir inspects top-level regular files in dir (ignoring dotfiles,
// symlinks, receipts, and subdirectories) and computes a collision-free grouping plan.
func PlanOrganizeDir(dir string) (OrganizePlan, error) {
	ents, err := os.ReadDir(dir)
	if err != nil {
		return OrganizePlan{}, err
	}
	plan := OrganizePlan{Dir: dir}
	plannedTargets := make(map[string]bool)

	for _, ent := range ents {
		name := ent.Name()
		if ent.IsDir() || strings.HasPrefix(name, ".") || name == organizeReceiptFilename {
			continue
		}
		info, err := ent.Info()
		if err != nil || info.Mode()&os.ModeSymlink != 0 || !info.Mode().IsRegular() {
			continue
		}
		cat := classifyFileCategory(filepath.Ext(name))
		src := filepath.Join(dir, name)
		dst, uerr := uniqueTargetPath(filepath.Join(dir, cat), name, plannedTargets)
		if uerr != nil {
			return OrganizePlan{}, uerr
		}
		plannedTargets[dst] = true
		plan.Moves = append(plan.Moves, OrganizeMove{
			From:     src,
			To:       dst,
			Category: cat,
		})
	}
	return plan, nil
}

// ApplyOrganizePlan executes PlanOrganizeDir and saves a reversible receipt.
func ApplyOrganizePlan(dir string) (receipt OrganizeReceipt, retErr error) {
	plan, err := PlanOrganizeDir(dir)
	if err != nil {
		return OrganizeReceipt{}, err
	}
	receipt = OrganizeReceipt{
		Dir:       dir,
		AppliedAt: time.Now().UTC().Format(time.RFC3339),
	}
	defer func() {
		if len(receipt.Moves) == 0 {
			return
		}
		raw, merr := json.MarshalIndent(receipt, "", "  ")
		if merr != nil {
			if retErr == nil {
				retErr = merr
			}
			return
		}
		if werr := os.WriteFile(filepath.Join(dir, organizeReceiptFilename), append(raw, '\n'), 0o600); werr != nil && retErr == nil {
			retErr = werr
		}
	}()
	for _, mv := range plan.Moves {
		if err := os.MkdirAll(filepath.Dir(mv.To), 0o755); err != nil {
			return receipt, err
		}
		if err := os.Rename(mv.From, mv.To); err != nil {
			return receipt, err
		}
		receipt.Moves = append(receipt.Moves, mv)
	}
	return receipt, nil
}

// strictlyInsideDir reports whether candidate resolves strictly within root
// (not equal to root, no traversal outside root, and not a symlink).
func strictlyInsideDir(root, candidate string) bool {
	if strings.TrimSpace(candidate) == "" {
		return false
	}
	rootAbs, err := filepath.Abs(root)
	if err != nil {
		return false
	}
	realRoot, err := filepath.EvalSymlinks(rootAbs)
	if err != nil {
		return false
	}
	candAbs, err := filepath.Abs(candidate)
	if err != nil {
		return false
	}
	rel, err := filepath.Rel(rootAbs, candAbs)
	if err != nil || rel == "." || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return false
	}
	if info, lerr := os.Lstat(candAbs); lerr == nil {
		if info.Mode()&os.ModeSymlink != 0 {
			return false
		}
		realCand, rerr := filepath.EvalSymlinks(candAbs)
		if rerr != nil {
			return false
		}
		rrel, rerr := filepath.Rel(realRoot, realCand)
		return rerr == nil && rrel != "." && rrel != ".." && !strings.HasPrefix(rrel, ".."+string(filepath.Separator))
	}
	// Candidate does not exist yet (e.g. restore target mv.From): resolve its
	// deepest existing ancestor so a symlink parent cannot redirect outside root.
	cur := filepath.Dir(candAbs)
	tail := []string{filepath.Base(candAbs)}
	for {
		if realCur, rerr := filepath.EvalSymlinks(cur); rerr == nil {
			resolved := realCur
			for i := len(tail) - 1; i >= 0; i-- {
				resolved = filepath.Join(resolved, tail[i])
			}
			rrel, rerr := filepath.Rel(realRoot, resolved)
			return rerr == nil && rrel != "." && rrel != ".." && !strings.HasPrefix(rrel, ".."+string(filepath.Separator))
		}
		parent := filepath.Dir(cur)
		if parent == cur {
			return false
		}
		tail = append(tail, filepath.Base(cur))
		cur = parent
	}
}

// UndoOrganizeDir reverses the last ApplyOrganizePlan using its saved receipt
// and removes any category subdirectories that become empty. Moves that fail
// safety checks or cannot be restored are retained in the receipt.
func UndoOrganizeDir(dir string) (int, error) {
	receiptPath := filepath.Join(dir, organizeReceiptFilename)
	raw, err := os.ReadFile(receiptPath)
	if err != nil {
		return 0, fmt.Errorf("work/workbench: no organize receipt found in %s: %w", dir, err)
	}
	var receipt OrganizeReceipt
	if err := json.Unmarshal(raw, &receipt); err != nil {
		return 0, err
	}
	restored := 0
	touchedDirs := make(map[string]bool)
	var remaining []OrganizeMove
	for i := len(receipt.Moves) - 1; i >= 0; i-- {
		mv := receipt.Moves[i]
		if !strictlyInsideDir(dir, mv.From) || !strictlyInsideDir(dir, mv.To) {
			remaining = append(remaining, mv)
			continue
		}
		if _, err := os.Lstat(mv.To); err != nil {
			remaining = append(remaining, mv)
			continue
		}
		if _, err := os.Lstat(mv.From); err == nil {
			remaining = append(remaining, mv)
			continue // never overwrite a newer file or symlink sitting at the original path
		}
		if err := os.Rename(mv.To, mv.From); err != nil {
			remaining = append(remaining, mv)
			continue
		}
		restored++
		touchedDirs[filepath.Dir(mv.To)] = true
	}
	for d := range touchedDirs {
		if !strictlyInsideDir(dir, d) {
			continue
		}
		if ents, err := os.ReadDir(d); err == nil && len(ents) == 0 {
			_ = os.Remove(d)
		}
	}
	if len(remaining) == 0 {
		_ = os.Remove(receiptPath)
	} else {
		// Restore original move order before persisting retained entries.
		for l, r := 0, len(remaining)-1; l < r; l, r = l+1, r-1 {
			remaining[l], remaining[r] = remaining[r], remaining[l]
		}
		receipt.Moves = remaining
		if updated, merr := json.MarshalIndent(receipt, "", "  "); merr == nil {
			_ = os.WriteFile(receiptPath, append(updated, '\n'), 0o600)
		}
	}
	return restored, nil
}

func classifyFileCategory(ext string) string {
	switch strings.ToLower(ext) {
	case ".pdf", ".doc", ".docx", ".rtf", ".odt":
		return "Documents"
	case ".xls", ".xlsx", ".csv", ".tsv", ".numbers":
		return "Spreadsheets"
	case ".ppt", ".pptx", ".key":
		return "Presentations"
	case ".md", ".txt", ".org", ".ics":
		return "Notes"
	case ".png", ".jpg", ".jpeg", ".webp", ".gif", ".svg", ".heic":
		return "Images"
	case ".zip", ".tar", ".gz", ".tgz", ".7z", ".rar":
		return "Archives"
	case ".go", ".py", ".ts", ".tsx", ".js", ".jsx", ".rs", ".c", ".cpp", ".h", ".java", ".sh", ".yaml", ".yml", ".json", ".toml", ".sql", ".html", ".css":
		return "Code"
	case ".mp4", ".mov", ".mkv", ".mp3", ".wav", ".m4a", ".flac":
		return "Media"
	default:
		return "Other"
	}
}

func uniqueTargetPath(dir, name string, planned map[string]bool) (string, error) {
	candidate := filepath.Join(dir, name)
	if !planned[candidate] {
		if _, err := os.Lstat(candidate); os.IsNotExist(err) {
			return candidate, nil
		}
	}
	ext := filepath.Ext(name)
	stem := strings.TrimSuffix(name, ext)
	for i := 1; i < 1000; i++ {
		c := filepath.Join(dir, fmt.Sprintf("%s-%d%s", stem, i, ext))
		if !planned[c] {
			if _, err := os.Lstat(c); os.IsNotExist(err) {
				return c, nil
			}
		}
	}
	return "", fmt.Errorf("work/workbench: too many filename collisions for %s in %s", name, dir)
}
