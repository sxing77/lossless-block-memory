package index

import (
	"database/sql"
	"encoding/json"
	"fmt"
	"math"
	"sort"
	"strings"
	"time"

	"github.com/lossless-block-memory/lbm/internal/tokenizer"
	"github.com/lossless-block-memory/lbm/internal/vault"
)

type SearchOptions struct {
	Project               string
	History               bool
	Query                 string
	RawFTSQuery           string   // optional pre-built FTS5 MATCH expression (bypasses BuildFTSQuery)
	Filter                string   // optional secondary FTS query (ANDed with Query)
	Exact                 bool     // disable automatic ASCII prefix expansion & synonym expansion
	Namespace             string   // optional namespace filter: chat | stash | notes | kb
	ExcludeNamespaces     []string // optional namespaces to exclude (e.g. ["stash"] in auto-recall)
	Types                 []string // source_type filter (e.g. chat, book, table, asset, ledger, decision, pin)
	Speakers              []string // speakers filter (matches if any or all; we match ANY speaker listed if comma-separated, or exact substring)
	Tags                  []string // tag filter
	Status                string   // ok | unreadable | "" (all)
	Session               string   // session_id prefix/exact filter
	ExcludeSessionID      string   // optional exact session_id to exclude (avoids self-recall echo chamber)
	ExcludeSessionAfterTS int64    // if > 0, only exclude ExcludeSessionID records with ts >= this timestamp
	SinceTS               int64
	UntilTS               int64
	Limit                 int
	Clustered             bool
}

type SearchHit struct {
	Project       string   `json:"project,omitempty"`
	Source        string   `json:"source,omitempty"`
	DecisionState string   `json:"decision_state,omitempty"`
	Category      string   `json:"category,omitempty"`
	Topic         string   `json:"topic,omitempty"`
	Evidence      []string `json:"ref_ids,omitempty"`
	Supersedes    string   `json:"supersedes,omitempty"`
	Revoke        string   `json:"revoke,omitempty"`
	Conflicts     string   `json:"conflicts,omitempty"`
	ExpiresAt     int64    `json:"expires_at,omitempty"`
	RefID         string   `json:"ref_id"`
	VaultAlias    string   `json:"vault,omitempty"`
	Namespace     string   `json:"namespace,omitempty"`
	Kind          string   `json:"kind"`
	TS            int64    `json:"ts"`
	SourceType    string   `json:"source_type"`
	SourcePath    string   `json:"source_path,omitempty"`
	Locator       string   `json:"locator,omitempty"`
	ExtractMethod string   `json:"extract_method,omitempty"`
	ExtractConf   float64  `json:"extract_conf,omitempty"`
	Status        string   `json:"status"`
	FailReason    string   `json:"fail_reason,omitempty"`
	SessionID     string   `json:"session_id,omitempty"`
	Seq           int      `json:"seq"`
	Speakers      string   `json:"speakers,omitempty"`
	Tags          string   `json:"tags,omitempty"`
	Summary       string   `json:"summary,omitempty"`
	Preview       string   `json:"preview,omitempty"`
	ContentSHA256 string   `json:"content_sha256,omitempty"`
	RecallCount   int      `json:"recall_count,omitempty"`
	Score         float64  `json:"score,omitempty"`
}

// SearchCluster groups hits by session + date window for compact token-saving output.
type SearchCluster struct {
	Key       string      `json:"key"`
	DateLabel string      `json:"date_label"`
	SessionID string      `json:"session_id"`
	Hits      []SearchHit `json:"hits"`
}

type SearchResult struct {
	TotalHits int             `json:"total_hits"`
	Hits      []SearchHit     `json:"hits"`
	Clusters  []SearchCluster `json:"clusters,omitempty"`
}

func Search(v *vault.Vault, opts SearchOptions) (SearchResult, error) {
	db, err := EnsureIndex(v)
	if err != nil {
		return SearchResult{}, err
	}
	defer db.Close()

	if opts.Limit <= 0 {
		opts.Limit = 30
	}

	aliases := vault.LoadAliasMap(v)
	var ftsParts []string
	if strings.TrimSpace(opts.RawFTSQuery) != "" {
		ftsParts = append(ftsParts, "("+opts.RawFTSQuery+")")
	} else if q := tokenizer.BuildFTSQueryWithAliases(opts.Query, opts.Exact, aliases); q != "" {
		ftsParts = append(ftsParts, "("+q+")")
	}
	if fq := tokenizer.BuildFTSQueryWithAliases(opts.Filter, opts.Exact, aliases); fq != "" {
		ftsParts = append(ftsParts, "("+fq+")")
	}
	ftsExpr := strings.Join(ftsParts, " AND ")

	var where []string
	var args []any

	useFTS := ftsExpr != ""
	var sqlQuery string
	if useFTS {
		where = append(where, "chunks_fts MATCH ?")
		args = append(args, ftsExpr)
	}

	if len(opts.Types) > 0 {
		ph := make([]string, len(opts.Types))
		for i, t := range opts.Types {
			ph[i] = "?"
			args = append(args, strings.TrimSpace(t))
		}
		where = append(where, "c.source_type IN ("+strings.Join(ph, ",")+")")
	}

	if opts.Namespace != "" {
		where = append(where, "c.namespace = ?")
		args = append(args, strings.ToLower(strings.TrimSpace(opts.Namespace)))
	}

	if len(opts.ExcludeNamespaces) > 0 {
		ph := make([]string, len(opts.ExcludeNamespaces))
		for i, ns := range opts.ExcludeNamespaces {
			ph[i] = "?"
			args = append(args, strings.ToLower(strings.TrimSpace(ns)))
		}
		where = append(where, "c.namespace NOT IN ("+strings.Join(ph, ",")+")")
	}

	if opts.Status != "" {
		where = append(where, "c.status = ?")
		args = append(args, opts.Status)
	}

	if opts.Session != "" {
		where = append(where, "c.session_id LIKE ?")
		args = append(args, opts.Session+"%")
	}

	if opts.ExcludeSessionID != "" {
		if opts.ExcludeSessionAfterTS > 0 {
			where = append(where, "NOT (c.session_id = ? AND c.ts >= ?)")
			args = append(args, opts.ExcludeSessionID, opts.ExcludeSessionAfterTS)
		} else {
			where = append(where, "c.session_id != ?")
			args = append(args, opts.ExcludeSessionID)
		}
	}

	if opts.SinceTS > 0 {
		where = append(where, "c.ts >= ?")
		args = append(args, opts.SinceTS)
	}
	if opts.UntilTS > 0 {
		where = append(where, "c.ts <= ?")
		args = append(args, opts.UntilTS)
	}

	// Speakers filter: match if ANY provided speaker appears in c.speakers (case-insensitive)
	if len(opts.Speakers) > 0 {
		var spConds []string
		for _, sp := range opts.Speakers {
			s := strings.TrimSpace(sp)
			if s == "" {
				continue
			}
			spConds = append(spConds, "LOWER(c.speakers) LIKE LOWER(?)")
			args = append(args, "%"+s+"%")
		}
		if len(spConds) > 0 {
			where = append(where, "("+strings.Join(spConds, " OR ")+")")
		}
	}

	// Tags filter: match if ANY provided tag appears in c.tags (or status matches e.g. unreadable)
	if len(opts.Tags) > 0 {
		var tgConds []string
		for _, tg := range opts.Tags {
			t := strings.TrimSpace(tg)
			if t == "" {
				continue
			}
			if strings.EqualFold(t, "unreadable") {
				tgConds = append(tgConds, "(c.status = 'unreadable' OR LOWER(c.tags) LIKE LOWER(?))")
				args = append(args, "%"+t+"%")
			} else {
				tgConds = append(tgConds, "LOWER(c.tags) LIKE LOWER(?)")
				args = append(args, "%"+t+"%")
			}
		}
		if len(tgConds) > 0 {
			where = append(where, "("+strings.Join(tgConds, " OR ")+")")
		}
	}

	// Apply eligibility before LIMIT so inactive or foreign rows cannot crowd out hits.
	events, err := vault.LoadAllLedgerEvents(v)
	if err != nil {
		return SearchResult{}, err
	}
	states := vault.Decisions(events, time.Now().Unix())
	ids := []string{}
	for id, d := range states {
		eligible := opts.History || d.State == "active" || d.State == "legacy"
		if opts.Project != "" {
			if eligible && d.Project == opts.Project {
				ids = append(ids, id)
			}
		} else if !eligible {
			ids = append(ids, id)
		}
	}
	encoded, err := json.Marshal(ids)
	if err != nil {
		return SearchResult{}, err
	}
	if opts.Project != "" {
		if strings.ContainsAny(opts.Project, ",\r\n") || strings.TrimSpace(opts.Project) != opts.Project {
			return SearchResult{}, fmt.Errorf("invalid project")
		}
		where = append(where, "((c.kind='ledger' AND c.ref_id IN (SELECT value FROM json_each(?))) OR (c.kind!='ledger' AND instr(','||c.tags||',',?)>0))")
		args = append(args, string(encoded), ",project:"+opts.Project+",")
	} else if len(ids) > 0 {
		where = append(where, "(c.kind!='ledger' OR c.ref_id NOT IN (SELECT value FROM json_each(?)))")
		args = append(args, string(encoded))
	}
	whereClause := ""
	if len(where) > 0 {
		whereClause = "WHERE " + strings.Join(where, " AND ")
	}

	// Over-fetch candidates slightly so drawer-authority reranking and content deduplication keep top-K full
	fetchLimit := opts.Limit * 3
	if fetchLimit < 60 {
		fetchLimit = 60
	}
	if fetchLimit > 300 {
		fetchLimit = 300
	}

	if useFTS {
		sqlQuery = fmt.Sprintf(`
SELECT c.ref_id, c.kind, c.namespace, c.ts, c.source_type, c.source_path, c.locator,
       c.extract_method, c.extract_conf, c.status, c.fail_reason,
       c.session_id, c.seq, c.speakers, c.tags, c.summary, c.preview, c.content_sha256,
       COALESCE(a.recall_count, 0) AS recall_count,
       bm25(chunks_fts) AS score
FROM chunks_fts
JOIN chunks c ON c.ref_id = chunks_fts.ref_id
LEFT JOIN access_stats a ON a.ref_id = c.ref_id
%s
ORDER BY score ASC, c.ts DESC
LIMIT ?`, whereClause)
	} else {
		sqlQuery = fmt.Sprintf(`
SELECT c.ref_id, c.kind, c.namespace, c.ts, c.source_type, c.source_path, c.locator,
       c.extract_method, c.extract_conf, c.status, c.fail_reason,
       c.session_id, c.seq, c.speakers, c.tags, c.summary, c.preview, c.content_sha256,
       COALESCE(a.recall_count, 0) AS recall_count,
       0.0 AS score
FROM chunks c
LEFT JOIN access_stats a ON a.ref_id = c.ref_id
%s
ORDER BY c.ts DESC, c.ref_id ASC
LIMIT ?`, whereClause)
	}
	args = append(args, fetchLimit)

	rows, err := db.Query(sqlQuery, args...)
	if err != nil {
		return SearchResult{}, fmt.Errorf("search query failed: %w", err)
	}
	defer rows.Close()

	hits, err := scanHits(rows)
	if err != nil {
		return SearchResult{}, err
	}

	for i := range hits {
		h := &hits[i]
		h.Source = h.SourceType
		if d, ok := states[h.RefID]; ok && h.Kind == "ledger" {
			h.Project, h.Source, h.DecisionState, h.Category, h.Topic = d.Project, d.Source, d.State, d.Category, d.Topic
			h.Evidence, h.Supersedes, h.Revoke, h.Conflicts, h.ExpiresAt = d.RefIDs, d.Supersedes, d.Revoke, d.Conflicts, d.ExpiresAt
		} else {
			for _, tag := range strings.Split(h.Tags, ",") {
				if strings.HasPrefix(tag, "project:") {
					h.Project = strings.TrimPrefix(tag, "project:")
					if opts.Project == "" || h.Project == opts.Project {
						break
					}
				}
			}
		}
	}
	if useFTS {
		applyAuthorityAndRecencyBoost(hits, opts.Query, time.Now().Unix())
		sort.SliceStable(hits, func(i, j int) bool {
			if hits[i].Score != hits[j].Score {
				return hits[i].Score < hits[j].Score // lower (more negative) is better
			}
			return hits[i].TS > hits[j].TS
		})
	}
	hits = deduplicateSearchHits(hits)
	if len(hits) > opts.Limit {
		hits = hits[:opts.Limit]
	}

	res := SearchResult{
		TotalHits: len(hits),
		Hits:      hits,
	}
	if opts.Clustered {
		res.Clusters = clusterHits(hits)
	}
	return res, nil
}

// applyAuthorityAndRecencyBoost adjusts BM25 scores by drawer authority (pins/decisions > notes > kb > chat > stash),
// gentle time-decay (stronger for episodic chat/stash, near-flat for evergreen notes/kb), recall utility,
// and exact contiguous phrase match bonus (dramatically improves multi-char Chinese proper noun precision).
func applyAuthorityAndRecencyBoost(hits []SearchHit, rawQuery string, nowTS int64) {
	// Extract normalized multi-char phrases (>= 3 runes) for contiguous substring bonus
	var phrases []string
	for _, field := range strings.Fields(tokenizer.Normalize(rawQuery)) {
		clean := strings.Trim(field, `"'*()[]`)
		if len([]rune(clean)) >= 3 {
			phrases = append(phrases, clean)
		}
	}

	for i := range hits {
		base := -hits[i].Score
		if base <= 0 {
			base = 0.01
		}
		weight := 1.0
		switch {
		case hits[i].Kind == "pin_lookup" || hits[i].SourceType == "decision":
			weight = 1.75
		case hits[i].Namespace == "notes":
			weight = 1.50
		case hits[i].Namespace == "kb":
			weight = 1.30
		case hits[i].Namespace == "chat":
			weight = 1.00
		case hits[i].Namespace == "stash":
			weight = 0.55
		}

		recency := 1.0
		if hits[i].TS > 0 && nowTS >= hits[i].TS {
			ageDays := float64(nowTS-hits[i].TS) / 86400.0
			if hits[i].Namespace == "chat" || hits[i].Namespace == "stash" {
				// Episodic content: [0.80, 1.18] — fresh chat clearly beats stale chat without overtaking curated notes/kb.
				recency = 0.80 + 0.38/(1.0+ageDays/21.0)
			} else {
				// Evergreen notes/kb/pins: gentle [0.96, 1.04] freshness tiebreaker.
				recency = 0.96 + 0.08/(1.0+ageDays/180.0)
			}
		}
		// Utility boost from real recall history (MFlashKV attention-utility analogue):
		// bounded [1.0, 1.24] so frequently recalled golden memories gently float up.
		utility := 1.0
		if hits[i].RecallCount > 0 {
			u := math.Log2(1.0 + float64(hits[i].RecallCount))
			if u > 3.0 {
				u = 3.0
			}
			utility = 1.0 + 0.08*u
		}
		// Exact contiguous phrase bonus (1.22x): elevates hits containing the intact Chinese/technical
		// proper noun over longer documents that only contain scattered CJK bigrams.
		phraseBonus := 1.0
		if len(phrases) > 0 {
			hay := tokenizer.Normalize(hits[i].Summary + " " + hits[i].Preview + " " + hits[i].SourcePath)
			matchedPhrases := 0
			for _, p := range phrases {
				if strings.Contains(hay, p) {
					matchedPhrases++
				}
			}
			if matchedPhrases > 0 {
				phraseBonus = 1.0 + 0.22*(float64(matchedPhrases)/float64(len(phrases)))
			}
		}
		hits[i].Score = -(base * weight * recency * utility * phraseBonus)
	}
}

// deduplicateSearchHits removes duplicate entries with identical ContentSHA256 (or identical summary+preview
// for legacy records lacking SHA) while preserving highest-ranked order.
func deduplicateSearchHits(hits []SearchHit) []SearchHit {
	if len(hits) <= 1 {
		return hits
	}
	seen := make(map[string]bool, len(hits))
	out := make([]SearchHit, 0, len(hits))
	for _, h := range hits {
		if h.DecisionState != "" {
			out = append(out, h)
			continue
		}
		key := ""
		if h.ContentSHA256 != "" {
			key = "sha:" + h.ContentSHA256
		} else if h.Preview != "" {
			key = "pre:" + strings.TrimSpace(h.Preview)
		} else if h.Summary != "" {
			key = "sum:" + strings.TrimSpace(h.Summary)
		}
		if key != "" {
			key = h.Project + "\x00" + key
			if seen[key] {
				continue
			}
			seen[key] = true
		}
		out = append(out, h)
	}
	return out
}

func scanHits(rows *sql.Rows) ([]SearchHit, error) {
	var hits []SearchHit
	for rows.Next() {
		var h SearchHit
		if err := rows.Scan(
			&h.RefID, &h.Kind, &h.Namespace, &h.TS, &h.SourceType, &h.SourcePath, &h.Locator,
			&h.ExtractMethod, &h.ExtractConf, &h.Status, &h.FailReason,
			&h.SessionID, &h.Seq, &h.Speakers, &h.Tags, &h.Summary, &h.Preview, &h.ContentSHA256,
			&h.RecallCount, &h.Score,
		); err != nil {
			return nil, err
		}
		hits = append(hits, h)
	}
	return hits, rows.Err()
}

// SearchFederated executes Search across multiple mounted vaults, merges hits by BM25 score & recency,
// and tags each hit with its source VaultAlias so agents know whether a hit came from `life`, `work`, or `project`.
func SearchFederated(vaults []vault.NamedVault, opts SearchOptions) (SearchResult, error) {
	if len(vaults) == 0 {
		return SearchResult{}, fmt.Errorf("no vaults available to search")
	}
	if len(vaults) == 1 {
		res, err := Search(vaults[0].Vault, opts)
		if err != nil {
			return SearchResult{}, err
		}
		for i := range res.Hits {
			res.Hits[i].VaultAlias = vaults[0].Alias
		}
		for ci := range res.Clusters {
			for hi := range res.Clusters[ci].Hits {
				res.Clusters[ci].Hits[hi].VaultAlias = vaults[0].Alias
			}
		}
		return res, nil
	}

	limit := opts.Limit
	if limit <= 0 {
		limit = 30
	}
	subOpts := opts
	subOpts.Clustered = false

	var merged []SearchHit
	for _, nv := range vaults {
		res, err := Search(nv.Vault, subOpts)
		if err != nil {
			continue
		}
		for _, h := range res.Hits {
			h.VaultAlias = nv.Alias
			merged = append(merged, h)
		}
	}

	sort.SliceStable(merged, func(i, j int) bool {
		if merged[i].Score != merged[j].Score {
			return merged[i].Score < merged[j].Score // BM25 in SQLite FTS5: lower (more negative) is better
		}
		return merged[i].TS > merged[j].TS
	})
	merged = deduplicateSearchHits(merged)
	if len(merged) > limit {
		merged = merged[:limit]
	}

	out := SearchResult{
		TotalHits: len(merged),
		Hits:      merged,
	}
	if opts.Clustered {
		out.Clusters = clusterHits(merged)
	}
	return out, nil
}

func clusterHits(hits []SearchHit) []SearchCluster {
	if len(hits) == 0 {
		return nil
	}
	clusterMap := make(map[string]*SearchCluster)
	var keys []string

	for _, h := range hits {
		dateLabel := "undated"
		if h.TS > 0 {
			dateLabel = time.Unix(h.TS, 0).Format("2006-01-02")
		}
		sid := h.SessionID
		if sid == "" {
			sid = h.SourcePath
		}
		if sid == "" {
			sid = h.SourceType
		}
		key := dateLabel + " | " + sid
		c, ok := clusterMap[key]
		if !ok {
			c = &SearchCluster{
				Key:       key,
				DateLabel: dateLabel,
				SessionID: sid,
			}
			clusterMap[key] = c
			keys = append(keys, key)
		}
		c.Hits = append(c.Hits, h)
	}

	// Sort clusters chronologically (undated last)
	sort.Slice(keys, func(i, j int) bool {
		if clusterMap[keys[i]].DateLabel == "undated" && clusterMap[keys[j]].DateLabel != "undated" {
			return false
		}
		if clusterMap[keys[i]].DateLabel != "undated" && clusterMap[keys[j]].DateLabel == "undated" {
			return true
		}
		return keys[i] < keys[j]
	})

	out := make([]SearchCluster, 0, len(keys))
	for _, k := range keys {
		c := clusterMap[k]
		sort.Slice(c.Hits, func(i, j int) bool {
			if c.Hits[i].TS != c.Hits[j].TS {
				return c.Hits[i].TS < c.Hits[j].TS
			}
			return c.Hits[i].Seq < c.Hits[j].Seq
		})
		out = append(out, *c)
	}
	return out
}
