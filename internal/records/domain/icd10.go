package domain

import (
	"context"
	"sort"
	"strings"
)

// Icd10 is one entry of the global ICD-10 catalog (public reference data, not tenant data).
type Icd10 struct {
	Code   string
	Name   string // English
	NameID string // Indonesian
	Group  string // WHO chapter
}

// Icd10Store is the catalog port. It has no facility argument on purpose: the table is global.
type Icd10Store interface {
	// SearchIcd10 returns up to limit entries ranked as RankIcd10 does, matching on the name of lang ("en" or "id").
	SearchIcd10(ctx context.Context, q, lang string, limit int) ([]Icd10, error)
	// GetIcd10 returns the entry for a normalized code, or ErrNotFound.
	GetIcd10(ctx context.Context, code string) (Icd10, error)
}

// Scores of the search ranking, best first.
const (
	ScoreExactCode  = 100
	ScoreCodePrefix = 80
	ScoreNamePrefix = 60
	ScoreAllWords   = 40
)

// SearchKey is a query prepared for matching: the lower-cased text, the code form (no dots or spaces) and the words.
type SearchKey struct {
	Text  string
	Code  string
	Words []string
}

// NewSearchKey prepares a query. An empty key (blank query) matches nothing.
func NewSearchKey(q string) SearchKey {
	t := strings.ToLower(strings.TrimSpace(q))
	return SearchKey{Text: t, Code: NormCode(t), Words: strings.Fields(t)}
}

// NormCode lower-cases s and drops dots and white space (the web app's norm()).
func NormCode(s string) string {
	return strings.Map(func(r rune) rune {
		switch r {
		case '.', ' ', '\t', '\n', '\r':
			return -1
		}
		return r
	}, strings.ToLower(s))
}

// Score ranks one entry against the key: exact code > code prefix > name prefix > every word contained in the name,
// 0 for no match. name is the entry's name in the searched language. SQL repeats these rules in the store; the two
// are kept in step by the shared tests in the store package.
func (k SearchKey) Score(code, name string) int {
	if k.Text == "" {
		return 0
	}
	n := strings.ToLower(name)
	c := NormCode(code)
	switch {
	case k.Code != "" && c == k.Code: // a query of only dots and spaces has no code form
		return ScoreExactCode
	case k.Code != "" && strings.HasPrefix(c, k.Code):
		return ScoreCodePrefix
	case strings.HasPrefix(n, k.Text):
		return ScoreNamePrefix
	}
	for _, w := range k.Words {
		if !strings.Contains(n, w) {
			return 0
		}
	}
	return ScoreAllWords
}

// RankIcd10 filters and orders an in-memory catalog the way the SQL search does (used by the in-memory fake and the
// ranking tests): by score, then by code.
func RankIcd10(catalog []Icd10, q, lang string, limit int) []Icd10 {
	k := NewSearchKey(q)
	type scored struct {
		e Icd10
		s int
	}
	var hits []scored
	for _, e := range catalog {
		name := e.Name
		if lang == "id" {
			name = e.NameID
		}
		if s := k.Score(e.Code, name); s > 0 {
			hits = append(hits, scored{e, s})
		}
	}
	sort.Slice(hits, func(i, j int) bool {
		if hits[i].s != hits[j].s {
			return hits[i].s > hits[j].s
		}
		return hits[i].e.Code < hits[j].e.Code
	})
	if limit > 0 && len(hits) > limit {
		hits = hits[:limit]
	}
	out := make([]Icd10, len(hits))
	for i, h := range hits {
		out[i] = h.e
	}
	return out
}
