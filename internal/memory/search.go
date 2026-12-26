// SPDX-License-Identifier: AGPL-3.0-or-later

package memory

import (
	"context"
	"database/sql"
	"encoding/json"
	"math"
	"sort"
	"strings"
	"time"

	"github.com/Xustalis/OpenPanda/internal/security"
	"github.com/Xustalis/OpenPanda/internal/util"
)

// Ranking constants (memory-and-autonomy-redesign.md, "排序算法"). The weights decide how a lexical and a
// semantic signal combine; decay is per tier; importance only exists on curated
// entries, so events and episodes always use the neutral multiplier.
const (
	semanticWeight = 0.7
	keywordWeight  = 0.3
	// The zero-dependency n-gram fallback is a lexical approximation, not a
	// semantic model. When it is the active embedder, keyword evidence carries
	// more weight and a vector-only candidate must clear a higher cosine floor.
	degradedSemanticWeight  = 0.45
	degradedKeywordWeight   = 0.55
	degradedVectorMinCosine = 0.45
	// kwScale maps absolute BM25 magnitude into [0,1): kw / (kw + kwScale).
	// A relative top-1 normalization made the best keyword hit always 1.0, so
	// every hit passed the relevance threshold regardless of strength.
	kwScale = 1.0
	// lexicalFloor keeps a genuine partial-token match whose hybrid score is
	// modest while still filtering very weak noise.
	lexicalFloor      = 0.18
	eventHalfLife     = 180 * 24 * time.Hour
	noteHalfLife      = 30 * 24 * time.Hour
	neutralImportance = 5
	// ownerEventImportance is the importance of an event the user typed in a
	// trusted channel; actedEventImportance that of unattended work whose
	// result the user accepted, edited or dismissed.
	ownerEventImportance = 8
	actedEventImportance = 7
	mmrLambda            = 0.7
	ftsCandidateLimit    = 200
	defaultMinScore      = 0.25
	vectorMinCosine      = 0.30
	recallThrottle       = 60 * time.Second
	mmrPoolLimit         = 50
	// fullScanBelow is the lexical-candidate count under which the vector pass
	// scans every row. Above that threshold, rerank stays bounded by
	// ftsCandidateLimit and any remaining budget supplements with the newest
	// non-lexical vectors (real embedders only), keeping synonym recall alive
	// without breaking the two-stage Pi 3B comparison cap.
	fullScanBelow = 20
)

// isDegradedEmbedder reports whether e is the zero-dependency n-gram fallback
// rather than a real embedding model.
func isDegradedEmbedder(e Embedder) bool {
	if e == nil {
		return false
	}
	if _, ok := e.(*LocalSemanticEmbedder); ok {
		return true
	}
	return strings.HasPrefix(e.ModelTag(), "local-ngram-int8")
}

// SearchOptions selects and shapes one retrieval. Empty Kinds or Subjects mean
// "any". MinScore applies to relevance before decay, so an old but relevant
// document stays eligible.
type SearchOptions struct {
	Query      string
	QueryVec   []byte
	TopK       int
	Kinds      []string
	Subjects   []string
	ProjectKey string
	MinScore   float64
	Now        time.Time
	// IncludeOutbox adds this node's own episodic writes that have not been
	// flushed to the primary yet, so a replica reads what it just wrote.
	IncludeOutbox bool
	// IncludePrivate opts in to local owner-private rows. Must ONLY be set for
	// local owner-interactive queries, never for outbound/agent/P2P paths.
	IncludePrivate bool
}

type searchCand struct {
	id      string
	kind    string
	scope   string
	ftsRank int
	kw      float64
	sem     float64
	vec     []byte
	// semKnown records that a vector of the query's model and dimension was
	// compared. Without one the semantic score is unknown, not zero.
	semKnown bool
	// kwAbsolute marks a keyword score that is already normalized (an
	// unflushed local event), so the indexed BM25 scale is left alone.
	kwAbsolute bool
}

// EmbedQuery embeds one query with the store's embedder and returns the vector
// together with the model tag it was produced under, so a caller can reuse the
// same vector for several searches in one turn.
func (s *LongTermStore) EmbedQuery(ctx context.Context, q string) ([]byte, string, error) {
	if s.embedder == nil || strings.TrimSpace(q) == "" {
		return nil, "", nil
	}
	vec, err := s.embedder.EmbedInt8(ctx, q)
	if err != nil {
		return nil, "", err
	}
	return vec, s.embedder.ModelTag(), nil
}

// Search runs the two-path retrieval: FTS5 BM25 recall (all terms first, any
// term only when nothing matched) and int8 cosine recall, merged by weight,
// then decayed per tier, weighted by importance and diversified with MMR.
func (s *LongTermStore) Search(ctx context.Context, opts SearchOptions) ([]SearchHit, error) {
	if opts.TopK <= 0 {
		opts.TopK = 5
	}
	now := opts.Now
	if now.IsZero() {
		now = s.now()
	}
	minScore := opts.MinScore
	if minScore <= 0 {
		minScore = defaultMinScore
	}
	queryVec := opts.QueryVec
	if len(queryVec) == 0 {
		if v, _, err := s.EmbedQuery(ctx, opts.Query); err == nil {
			queryVec = v
		}
	}

	ftsRows, err := s.ftsRecall(ctx, opts.Query, opts.Kinds, ftsCandidateLimit)
	if err != nil {
		return nil, err
	}
	cands := make(map[string]*searchCand, len(ftsRows))
	var order []string
	kwMax := 0.0
	for i, r := range ftsRows {
		cands[r.id] = &searchCand{id: r.id, kind: r.kind, scope: r.scope, ftsRank: i + 1, kw: r.score}
		order = append(order, r.id)
		if r.score > kwMax {
			kwMax = r.score
		}
	}
	// BM25 magnitudes shrink toward zero on tiny corpora (<= 3 indexed docs)
	// where IDF is non-positive. Only fall back to relative scaling on those
	// tiny indices; on a real corpus keep the strict absolute kw / (kw + kwScale)
	// mapping so weak keyword hits never inflate to 0.667 and suppress lane-two
	// deep recall.
	kwScaleEff := kwScale
	if kwMax > 0 && kwMax < kwScaleEff {
		var tinyCount int
		_ = s.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM (SELECT 1 FROM memory_fts LIMIT 4)`).Scan(&tinyCount)
		if tinyCount <= 3 {
			kwScaleEff = kwMax * 0.5
		}
	}

	if len(queryVec) > 0 {
		fullScan := len(cands) < fullScanBelow
		if err := s.vectorRecall(ctx, queryVec, cands, &order, fullScan); err != nil {
			return nil, err
		}
	}
	semWeight, kwWeight := semanticWeight, keywordWeight
	if isDegradedEmbedder(s.embedder) {
		semWeight, kwWeight = degradedSemanticWeight, degradedKeywordWeight
	}
	var outboxDocs map[string]docMeta
	if opts.IncludeOutbox {
		outboxDocs = s.outboxCandidates(ctx, opts.Query, queryVec, cands, &order, opts.IncludePrivate)
	}

	type scored struct {
		hit SearchHit
		vec []byte
	}
	computeRel := func(c *searchCand, kwNorm float64) float64 {
		switch {
		case c.semKnown:
			return semWeight*c.sem + kwWeight*kwNorm
		case kwNorm > 0:
			// No vector of the query's model and dimension exists for this
			// document, so its semantic score is unknown rather than zero.
			// Scoring it as zero puts the whole lexical path under the
			// threshold the moment the embedding endpoint is unavailable.
			return kwNorm
		}
		return 0
	}
	pool := make([]scored, 0, len(order))
	for _, id := range order {
		c, ok := cands[id]
		if !ok {
			continue
		}
		kwNorm := 0.0
		switch {
		case c.kwAbsolute:
			kwNorm = c.kw
		case c.kw > 0:
			kwNorm = c.kw / (c.kw + kwScaleEff)
		}
		rel := computeRel(c, kwNorm)
		meta, metaOK := docMeta{}, false
		if outboxDocs != nil {
			meta, metaOK = outboxDocs[c.id]
		}
		if !metaOK && (rel >= minScore || c.ftsRank > 0) {
			meta, metaOK = s.resolveDoc(ctx, c.id, c.kind, opts.IncludePrivate)
		}
		if metaOK && c.ftsRank > 0 && rel < minScore {
			// BM25's IDF term collapses to zero on tiny corpora or when a query
			// token appears in half the store, leaving a real lexical match
			// unscored. Fall back to the share of content query tokens the
			// document carries before rejecting it.
			if cov := queryTokenCoverage(opts.Query, meta.content); cov > kwNorm {
				kwNorm = cov
				rel = computeRel(c, kwNorm)
			}
		}
		if rel < minScore {
			if c.ftsRank == 0 || kwNorm < lexicalFloor {
				continue
			}
		}
		if !metaOK {
			meta, metaOK = s.resolveDoc(ctx, c.id, c.kind, opts.IncludePrivate)
		}
		if !metaOK || meta.content == "" {
			continue
		}
		if len(opts.Subjects) > 0 && !containsString(opts.Subjects, meta.subject) {
			continue
		}
		// A vector-only candidate never passed the lexical kind filter, so the
		// kind is enforced again on the resolved document.
		if len(opts.Kinds) > 0 && !containsString(opts.Kinds, meta.kind) {
			continue
		}
		if opts.ProjectKey != "" && !meta.hasProject(opts.ProjectKey) {
			continue
		}
		age := now.Sub(time.Unix(meta.ts, 0))
		if age < 0 {
			age = 0
		}
		final := rel * decayFor(meta.kind, meta.granularity, age) * importanceFor(meta)
		pool = append(pool, scored{
			hit: SearchHit{
				DocID:      c.id,
				Scope:      meta.subject,
				Content:    meta.content,
				Score:      final,
				Kind:       meta.kind,
				Subject:    meta.subject,
				Importance: meta.importance,
				AgeDays:    age.Hours() / 24,
				Rel:        rel,
				Sem:        c.sem,
				KW:         kwNorm,
			},
			vec: c.vec,
		})
	}
	sort.SliceStable(pool, func(i, j int) bool { return pool[i].hit.Score > pool[j].hit.Score })
	if len(pool) > mmrPoolLimit {
		pool = pool[:mmrPoolLimit]
	}

	selected := mmrSelect(pool, opts.TopK,
		func(a, b scored) float64 {
			if len(a.vec) > 0 && len(b.vec) > 0 && len(a.vec) == len(b.vec) {
				return CosineInt8(a.vec, b.vec)
			}
			return tokenJaccard(a.hit.Content, b.hit.Content)
		},
		func(sc scored) float64 { return sc.hit.Score },
	)

	out := make([]SearchHit, 0, len(selected))
	for _, sc := range selected {
		out = append(out, sc.hit)
	}
	s.bumpRecall(ctx, out, now)
	return out, nil
}

func outboxPayloadPrivate(raw string) bool {
	if hasPrivatePayloadMarker(raw) {
		return true
	}
	var m map[string]any
	if json.Unmarshal([]byte(raw), &m) == nil {
		if v, ok := m["visibility"].(string); ok && strings.EqualFold(strings.TrimSpace(v), string(VisibilityPrivate)) {
			return true
		}
		if txt, ok := m["text"].(string); ok && hasPrivatePayloadMarker(txt) {
			return true
		}
	}
	return false
}

// outboxSearchLimit bounds how many unflushed local events one search reads.
const outboxSearchLimit = 50

// outboxCandidates adds this node's unflushed episodic writes to the candidate
// set. They are not in the chain and not in the index, so their lexical score
// is the share of query tokens their payload carries — a scale of its own,
// never mixed into the BM25 normalization of the indexed documents — and
// their vector is computed now, for this search only.
func (s *LongTermStore) outboxCandidates(ctx context.Context, query string, queryVec []byte, cands map[string]*searchCand, order *[]string, includePrivate bool) map[string]docMeta {
	rows, err := s.db.QueryContext(ctx,
		`SELECT idempotency_key, op_kind, payload_json, created_at FROM memory_sync_outbox
		 WHERE op_kind IN ('event', 'quick_capture') AND flushed_at = 0 ORDER BY created_at DESC LIMIT ?`, outboxSearchLimit)
	if err != nil {
		return nil
	}
	type rawOutboxRow struct {
		key, opKind, raw string
		createdAt        int64
	}
	var rawRows []rawOutboxRow
	for rows.Next() {
		var r rawOutboxRow
		if rows.Scan(&r.key, &r.opKind, &r.raw, &r.createdAt) == nil {
			rawRows = append(rawRows, r)
		}
	}
	_ = rows.Close()

	var queryTokens []string
	for _, tok := range ftsQueryTokens(query) {
		queryTokens = append(queryTokens, strings.Trim(tok, `"`))
	}
	docs := make(map[string]docMeta)
	for _, r := range rawRows {
		key, opKind, raw, createdAt := r.key, r.opKind, r.raw, r.createdAt
		var body outboxEvent
		if opKind == "quick_capture" {
			body = outboxEvent{
				EventID:     key,
				Kind:        "quick_capture",
				Scope:       "user",
				Subject:     "user",
				OriginClass: string(OriginOwner),
				Payload:     raw,
				CreatedAt:   createdAt,
			}
		} else if json.Unmarshal([]byte(raw), &body) != nil || body.EventID == "" {
			continue
		}
		if _, exists := cands[body.EventID]; exists {
			continue
		}
		if !includePrivate && outboxPayloadPrivate(body.Payload) {
			continue
		}
		sens := security.ClassifySensitivity(body.Payload)
		if sens == security.SensitivityS0 {
			continue
		}
		haystack := " " + PreTokenizeFTS(body.Payload) + " "
		kw := 0.0
		for _, tok := range queryTokens {
			if strings.Contains(haystack, " "+tok+" ") {
				kw++
			}
		}
		sem := 0.0
		semKnown := false
		var vec []byte
		// Privacy boundary: only S2 payloads are sent to the embedder.
		if len(queryVec) > 0 && s.embedder != nil && sens == security.SensitivityS2 {
			if v, verr := s.embedder.EmbedInt8(ctx, truncateRunes(body.Payload, 2000)); verr == nil && len(v) == len(queryVec) {
				sem = CosineInt8(queryVec, v)
				semKnown = true
				vec = v
			}
		}
		if kw == 0 && sem < vectorMinCosine {
			continue
		}
		kwNorm := 0.0
		if len(queryTokens) > 0 {
			kwNorm = kw / float64(len(queryTokens))
		}
		cands[body.EventID] = &searchCand{
			id: body.EventID, kind: "event", scope: body.Scope,
			kw: kwNorm, kwAbsolute: true, sem: sem, semKnown: semKnown, vec: vec,
		}
		*order = append(*order, body.EventID)
		docs[body.EventID] = docMeta{
			kind: "event", subject: body.Subject, content: body.Payload, ts: body.CreatedAt,
			importance: eventImportance(OriginClass(body.OriginClass), body.Payload),
		}
	}
	return docs
}

// ftsRow is one lexical hit; score is -bm25 so that higher is better.
type ftsRow struct {
	id, kind, scope string
	score           float64
}

// ftsRecall runs the lexical path with an OR query so a partial match is
// never lost when another document matches every token. All-token matches are
// boosted above partial ones. Stopwords are removed from the query tokens
// before the MATCH expression is built.
func (s *LongTermStore) ftsRecall(ctx context.Context, query string, kinds []string, limit int) ([]ftsRow, error) {
	tokens := ftsQueryTokens(query)
	if len(tokens) == 0 {
		return nil, nil
	}
	run := func(join string) ([]ftsRow, error) {
		sqlText := `SELECT doc_id, kind, scope, bm25(memory_fts) FROM memory_fts WHERE memory_fts MATCH ?`
		args := []any{strings.Join(tokens, join)}
		if len(kinds) > 0 {
			sqlText += ` AND kind IN (` + strings.TrimSuffix(strings.Repeat("?,", len(kinds)), ",") + `)`
			for _, k := range kinds {
				args = append(args, k)
			}
		}
		sqlText += ` ORDER BY bm25(memory_fts) LIMIT ?`
		args = append(args, limit)
		rows, err := s.db.QueryContext(ctx, sqlText, args...)
		if err != nil {
			return nil, err
		}
		defer rows.Close()
		var out []ftsRow
		for rows.Next() {
			var r ftsRow
			var bm25 float64
			var kind sql.NullString
			if err := rows.Scan(&r.id, &kind, &r.scope, &bm25); err != nil {
				return nil, err
			}
			r.kind = kind.String
			r.score = -bm25
			out = append(out, r)
		}
		return out, rows.Err()
	}
	rows, err := run(" OR ")
	if err != nil {
		return nil, err
	}
	if len(tokens) < 2 {
		return rows, nil
	}
	andRows, err := run(" AND ")
	if err != nil || len(andRows) == 0 {
		return rows, nil
	}
	const allTokenBoost = 1.35
	byID := make(map[string]int, len(rows))
	for i, r := range rows {
		byID[r.id] = i
	}
	for _, ar := range andRows {
		if idx, ok := byID[ar.id]; ok {
			rows[idx].score = ar.score * allTokenBoost
		} else {
			rows = append(rows, ftsRow{id: ar.id, kind: ar.kind, scope: ar.scope, score: ar.score * allTokenBoost})
		}
	}
	sort.SliceStable(rows, func(i, j int) bool { return rows[i].score > rows[j].score })
	if len(rows) > limit {
		rows = rows[:limit]
	}
	return rows, nil
}

// ftsQueryTokens returns the quoted, deduplicated FTS tokens of a query: Han
// bigrams for Chinese runs, lowercased words for Latin and numeric runs.
// Stopwords are dropped unless the query consists only of them.
func ftsQueryTokens(query string) []string {
	pre := PreTokenizeFTS(query)
	if pre == "" {
		return nil
	}
	raw := strings.Fields(pre)
	kept := make([]string, 0, len(raw))
	for _, tok := range raw {
		if ftsTokenIsStopword(tok) {
			continue
		}
		kept = append(kept, tok)
	}
	if len(kept) == 0 {
		kept = raw
	}
	const maxFTSQueryTokens = 32
	seen := make(map[string]struct{})
	var out []string
	for _, tok := range kept {
		if _, ok := seen[tok]; ok {
			continue
		}
		seen[tok] = struct{}{}
		out = append(out, `"`+strings.ReplaceAll(tok, `"`, `""`)+`"`)
		if len(out) >= maxFTSQueryTokens {
			break
		}
	}
	sort.Strings(out)
	return out
}

func ftsTokenIsStopword(tok string) bool {
	tok = strings.ToLower(strings.TrimSpace(tok))
	if tok == "" {
		return true
	}
	if util.IsStopword(tok) {
		return true
	}
	runes := []rune(tok)
	if len(runes) == 2 {
		return util.IsCJKFunctionWord(string(runes[0])) && util.IsCJKFunctionWord(string(runes[1]))
	}
	return false
}

// queryTokenCoverage is the share of the query's content tokens present in a
// document. It is a fallback keyword score for lexical candidates whose BM25
// magnitude collapsed to zero.
func queryTokenCoverage(query, content string) float64 {
	q := ftsQueryTokens(query)
	if len(q) == 0 {
		return 0
	}
	docTokens := make(map[string]struct{})
	for _, tok := range strings.Fields(PreTokenizeFTS(content)) {
		docTokens[strings.ToLower(tok)] = struct{}{}
	}
	matched := 0
	for _, qt := range q {
		tok := strings.Trim(qt, `"`)
		tok = strings.ReplaceAll(tok, `""`, `"`)
		if _, ok := docTokens[strings.ToLower(tok)]; ok {
			matched++
		}
	}
	return float64(matched) / float64(len(q))
}

// bigramTokenSet returns normalized Han-bigram and Latin-word tokens with
// stopwords dropped (unless the input contains only stopwords).
func bigramTokenSet(s string) map[string]struct{} {
	pre := PreTokenizeFTS(s)
	if pre == "" {
		return nil
	}
	raw := strings.Fields(pre)
	out := make(map[string]struct{}, len(raw))
	for _, tok := range raw {
		if ftsTokenIsStopword(tok) {
			continue
		}
		out[strings.ToLower(tok)] = struct{}{}
	}
	if len(out) == 0 {
		for _, tok := range raw {
			out[strings.ToLower(tok)] = struct{}{}
		}
	}
	return out
}

// vectorRowsSQL builds the statement that reads the vector rows one search
// compares against. Only rows of the query vector's dimension and model can
// match it, and the rerank pass reads the lexical candidates alone: without
// that bound every search pulls the whole vector table into memory only to
// skip most of it. Trigger vectors ("trig:*") are excluded because search only
// resolves document rows.
func vectorRowsSQL(fullScan bool, ids []string, dims int, tag string) (string, []any) {
	sqlText := `SELECT doc_id, model_tag, dims, vec FROM memory_vectors WHERE dims = ? AND (? = '' OR model_tag = ?) AND doc_id NOT LIKE 'trig:%'`
	args := []any{dims, tag, tag}
	if fullScan {
		return sqlText, args
	}
	if len(ids) == 0 {
		return "", nil
	}
	sqlText += ` AND doc_id IN (` + strings.TrimSuffix(strings.Repeat("?,", len(ids)), ",") + `)`
	for _, id := range ids {
		args = append(args, id)
	}
	return sqlText, args
}

// vectorRecall scores the vector path. With fullScan it compares every row
// whose model tag and dimension match the query vector; otherwise it only
// reranks the lexical shortlist.
func (s *LongTermStore) vectorRecall(ctx context.Context, queryVec []byte, cands map[string]*searchCand, order *[]string, fullScan bool) error {
	wantTag := ""
	if s.embedder != nil {
		wantTag = s.embedder.ModelTag()
	}
	var ids []string
	if !fullScan {
		for _, id := range *order {
			if _, ok := cands[id]; ok {
				ids = append(ids, id)
			}
		}
	}
	sqlText, args := vectorRowsSQL(fullScan, ids, len(queryVec), wantTag)
	if sqlText == "" {
		return nil
	}
	rows, err := s.db.QueryContext(ctx, sqlText, args...)
	if err != nil {
		return err
	}
	scanRows := func(rows *sql.Rows, allowNew bool) error {
		defer rows.Close()
		for rows.Next() {
			var id, tag string
			var dims int
			var blob []byte
			if err := rows.Scan(&id, &tag, &dims, &blob); err != nil {
				return err
			}
			if dims != len(queryVec) || len(blob) != len(queryVec) {
				continue
			}
			if wantTag != "" && tag != wantTag {
				continue
			}
			c, known := cands[id]
			if !known {
				if !allowNew {
					continue
				}
				c = &searchCand{id: id}
				cands[id] = c
				*order = append(*order, id)
			}
			s.vecCompares.Add(1)
			c.semKnown = true
			if cos := CosineInt8(queryVec, blob); cos > c.sem {
				c.sem = cos
				c.vec = blob
			}
		}
		return rows.Err()
	}
	if err := scanRows(rows, fullScan); err != nil {
		return err
	}
	// When the lexical shortlist sat between fullScanBelow and ftsCandidateLimit,
	// spend only the remaining comparison budget on recent unseen vectors so
	// pure semantic/synonym matches stay reachable while total comparisons
	// never exceed ftsCandidateLimit.
	if !fullScan && !isDegradedEmbedder(s.embedder) && len(ids) < ftsCandidateLimit {
		budget := ftsCandidateLimit - len(ids)
		suppSQL := `SELECT doc_id, model_tag, dims, vec FROM memory_vectors WHERE dims = ? AND (? = '' OR model_tag = ?) AND doc_id NOT LIKE 'trig:%'`
		suppArgs := []any{len(queryVec), wantTag, wantTag}
		if len(ids) > 0 {
			suppSQL += ` AND doc_id NOT IN (` + strings.TrimSuffix(strings.Repeat("?,", len(ids)), ",") + `)`
			for _, id := range ids {
				suppArgs = append(suppArgs, id)
			}
		}
		suppSQL += ` ORDER BY updated_at DESC LIMIT ?`
		suppArgs = append(suppArgs, budget)
		if srows, serr := s.db.QueryContext(ctx, suppSQL, suppArgs...); serr == nil {
			_ = scanRows(srows, true)
		}
	}
	// A vector-only candidate must still clear the cosine floor, or a single
	// shared character would make every document look related. The fallback
	// n-gram embedder needs a higher floor than a real model.
	vecFloor := vectorMinCosine
	if isDegradedEmbedder(s.embedder) {
		vecFloor = degradedVectorMinCosine
	}
	for _, id := range *order {
		c := cands[id]
		if c == nil {
			continue
		}
		if c.ftsRank == 0 && c.sem < vecFloor {
			delete(cands, id)
		}
	}
	return nil
}

type docMeta struct {
	kind        string
	subject     string
	content     string
	granularity string
	importance  int
	ts          int64
	projects    []string
}

func (m docMeta) hasProject(key string) bool {
	for _, p := range m.projects {
		if p == key {
			return true
		}
	}
	return false
}

// resolveDoc loads the content and ranking metadata of one indexed document.
// An empty kind (a vector-only candidate the lexical path never saw) is
// resolved from the index, then by trying each kind.
func (s *LongTermStore) resolveDoc(ctx context.Context, id, kind string, includePrivate bool) (docMeta, bool) {
	if kind == "" {
		var indexed string
		if err := s.db.QueryRowContext(ctx, `SELECT kind FROM memory_fts WHERE doc_id = ? LIMIT 1`, id).Scan(&indexed); err == nil {
			kind = indexed
		}
	}
	if kind == "" {
		for _, k := range []string{"entry", "event", "episode", "fact"} {
			if m, ok := s.resolveDoc(ctx, id, k, includePrivate); ok {
				return m, true
			}
		}
		return docMeta{}, false
	}
	if fn, ok := s.externalResolver(kind); ok {
		subject, content, ts, found := fn(ctx, id)
		if !found {
			return docMeta{}, false
		}
		return docMeta{kind: kind, subject: subject, content: content, ts: ts}, true
	}
	visClause := ` AND visibility!='private'`
	if includePrivate {
		visClause = ``
	}
	switch kind {
	case "event":
		var m docMeta
		var origin string
		m.kind = "event"
		err := s.db.QueryRowContext(ctx,
			`SELECT payload_json, subject, created_at, origin_class FROM memory_events WHERE event_id = ? AND deleted_at = 0`+visClause, id).
			Scan(&m.content, &m.subject, &m.ts, &origin)
		m.importance = eventImportance(OriginClass(origin), m.content)
		return m, err == nil
	case "entry":
		var m docMeta
		var observed, updated int64
		var projects string
		m.kind = "entry"
		err := s.db.QueryRowContext(ctx,
			`SELECT content, subject, importance, observed_at, updated_at, project_keys FROM memory_entries WHERE entry_id = ? AND status = 'active'`+visClause, id).
			Scan(&m.content, &m.subject, &m.importance, &observed, &updated, &projects)
		m.ts = observed
		if m.ts == 0 {
			m.ts = updated
		}
		m.projects = decodeStringList(projects)
		return m, err == nil
	case "episode":
		var m docMeta
		m.kind = "episode"
		m.subject = "episode"
		err := s.db.QueryRowContext(ctx,
			`SELECT summary, granularity, created_at FROM memory_episodes WHERE episode_id = ?`+visClause, id).
			Scan(&m.content, &m.granularity, &m.ts)
		return m, err == nil
	case "fact":
		var m docMeta
		m.kind = "fact"
		err := s.db.QueryRowContext(ctx,
			`SELECT content, scope, updated_at FROM memory_facts WHERE fact_id = ? AND valid_to = 0`+visClause, id).
			Scan(&m.content, &m.subject, &m.ts)
		return m, err == nil
	}
	return docMeta{}, false
}

func decayFor(kind, granularity string, age time.Duration) float64 {
	switch kind {
	case "event":
		return halfLifeDecay(age, eventHalfLife)
	case "episode":
		switch granularity {
		case "capture", "daily":
			return halfLifeDecay(age, noteHalfLife)
		}
	}
	return 1
}

func halfLifeDecay(age, halfLife time.Duration) float64 {
	if age <= 0 {
		return 1
	}
	return math.Pow(2, -float64(age)/float64(halfLife))
}

// eventImportance is the importance an event carries without a model in the
// loop: the user's own words, and unattended work the user then acted on,
// outrank a passive observation. It is what keeps the tiered decay from
// burying the events that matter most first.
func eventImportance(origin OriginClass, payload string) int {
	if origin == OriginOwner {
		return ownerEventImportance
	}
	var fields map[string]any
	if json.Unmarshal([]byte(payload), &fields) == nil {
		if acted, _ := fields["user_acted"].(bool); acted {
			return actedEventImportance
		}
	}
	return neutralImportance
}

func importanceFor(m docMeta) float64 {
	imp := m.importance
	if imp <= 0 {
		imp = neutralImportance
	}
	return float64(imp) / float64(neutralImportance)
}

// mmrSelect greedily picks topK documents balancing relevance against
// redundancy with the already selected ones.
func mmrSelect[T any](pool []T, topK int, sim func(a, b T) float64, score func(T) float64) []T {
	if topK <= 0 || len(pool) == 0 {
		return nil
	}
	remaining := make([]T, len(pool))
	copy(remaining, pool)
	var selected []T
	for len(selected) < topK && len(remaining) > 0 {
		best := 0
		bestScore := math.Inf(-1)
		for i, c := range remaining {
			maxSim := 0.0
			for _, s := range selected {
				if v := sim(c, s); v > maxSim {
					maxSim = v
				}
			}
			v := mmrLambda*score(c) - (1-mmrLambda)*maxSim
			if v > bestScore {
				best, bestScore = i, v
			}
		}
		selected = append(selected, remaining[best])
		remaining = append(remaining[:best], remaining[best+1:]...)
	}
	return selected
}

// bumpRecall records that curated entries were actually returned, throttled so
// a burst of searches in one turn counts once.
func (s *LongTermStore) bumpRecall(ctx context.Context, hits []SearchHit, now time.Time) {
	cutoff := now.Add(-recallThrottle).Unix()
	for _, h := range hits {
		if h.Kind != "entry" {
			continue
		}
		_, _ = s.db.ExecContext(ctx,
			`UPDATE memory_entries SET recall_count = recall_count + 1, last_recalled_at = ?
			 WHERE entry_id = ? AND last_recalled_at <= ?`,
			now.Unix(), h.DocID, cutoff)
	}
}

// VectorCompares reports how many exact cosine comparisons the last searches
// performed; ResetVectorCompares zeroes it. Both exist for the latency budget
// tests and diagnostics.
func (s *LongTermStore) VectorCompares() int64 { return s.vecCompares.Load() }

// ResetVectorCompares zeroes the comparison counter.
func (s *LongTermStore) ResetVectorCompares() { s.vecCompares.Store(0) }

func containsString(list []string, v string) bool {
	for _, x := range list {
		if x == v {
			return true
		}
	}
	return false
}
