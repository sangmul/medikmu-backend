package service

import (
	"fmt"
	"math"
	"regexp"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/sangmul/medikmu-backend/internal/mytax/domain"
)

const maxAmount = 10_000_000_000_000 // 1e13: more is a typo

var (
	accountRun = regexp.MustCompile(`\d{9,}`)
	taxIDRe    = regexp.MustCompile(`^[0-9]{15,16}$`)
	idRe       = regexp.MustCompile(`^[A-Za-z0-9_.:-]{1,64}$`)
	separators = strings.NewReplacer(".", "", "-", "", " ", "")
)

// NormalizeTaxID strips dots, dashes and spaces and checks for 15 or 16 digits; empty stays empty.
func NormalizeTaxID(v string) (string, bool) {
	v = separators.Replace(strings.TrimSpace(v))
	return v, v == "" || taxIDRe.MatchString(v)
}

func inList(v string, list []string) bool {
	for _, x := range list {
		if x == v {
			return true
		}
	}
	return false
}

type problems map[string]string

func (p problems) add(path, msg string) {
	if _, ok := p[path]; !ok {
		p[path] = msg
	}
}

func text(p problems, path, v string, min, max int) string {
	v = strings.TrimSpace(v)
	n := utf8.RuneCountInString(v)
	if n < min {
		p.add(path, "at least "+fmt.Sprint(min)+" characters")
	}
	if n > max {
		p.add(path, "at most "+fmt.Sprint(max)+" characters")
	}
	return v
}

func amount(p problems, path string, v int64) {
	switch {
	case v < 0:
		p.add(path, "whole rupiah, zero or more")
	case v > maxAmount:
		p.add(path, "too large, check the zeros")
	}
}

// Normalize checks the worksheet and returns it cleaned (trimmed text, tax ID without separators, no nil lists or maps). The error
// carries every problem by path, for example income[0].amount, family.spouse or rules.layers.
func Normalize(ws domain.Worksheet) (domain.Worksheet, *domain.ValidationError) {
	p := problems{}
	if ws.Income == nil {
		ws.Income = []domain.IncomeItem{}
	}
	if ws.Assets == nil {
		ws.Assets = []domain.AssetItem{}
	}
	if ws.Debts == nil {
		ws.Debts = []domain.DebtItem{}
	}
	if ws.Documents == nil {
		ws.Documents = map[string]string{}
	}
	if ws.Done == nil {
		ws.Done = map[string]bool{}
	}
	if len(ws.Income) > domain.MaxItemsPerList {
		p.add("income", "at most 200 items")
	}
	if len(ws.Assets) > domain.MaxItemsPerList {
		p.add("assets", "at most 200 items")
	}
	if len(ws.Debts) > domain.MaxItemsPerList {
		p.add("debts", "at most 200 items")
	}
	seen := map[string]bool{}
	id := func(path, v string) {
		switch {
		case !idRe.MatchString(v):
			p.add(path, "1 to 64 letters, digits or - _ . :")
		case seen[v]:
			p.add(path, "used twice")
		}
		seen[v] = true
	}
	for i := range ws.Income {
		it, path := &ws.Income[i], fmt.Sprintf("income[%d].", i)
		id(path+"id", it.ID)
		if !inList(it.Section, domain.IncomeSections) {
			p.add(path+"section", "one of salary, freelance, rent, abroad")
		}
		it.Label = text(p, path+"label", it.Label, 2, 200)
		amount(p, path+"amount", it.Amount)
		if it.DocNeeded != nil {
			v := text(p, path+"doc_needed", *it.DocNeeded, 0, 200)
			if v == "" {
				it.DocNeeded = nil
			} else {
				it.DocNeeded = &v
			}
		}
	}
	for i := range ws.Assets {
		it, path := &ws.Assets[i], fmt.Sprintf("assets[%d].", i)
		id(path+"id", it.ID)
		if !inList(it.Section, domain.AssetSections) {
			p.add(path+"section", "one of cash, invest, land, vehicle")
		}
		it.Label = text(p, path+"label", it.Label, 2, 200)
		amount(p, path+"amount", it.Amount)
	}
	for i := range ws.Debts {
		it, path := &ws.Debts[i], fmt.Sprintf("debts[%d].", i)
		id(path+"id", it.ID)
		it.Label = text(p, path+"label", it.Label, 2, 200)
		amount(p, path+"amount", it.Amount)
	}

	f := &ws.Family
	if f.Marital != "single" && f.Marital != "married" {
		p.add("family.marital", "single or married")
	}
	if f.SpouseReturn != "separate" && f.SpouseReturn != "combined" {
		p.add("family.spouse_return", "separate or combined")
	}
	if v, ok := NormalizeTaxID(f.TaxID); !ok {
		p.add("family.tax_id", "15 or 16 digits")
	} else {
		f.TaxID = v
	}
	f.Spouse = text(p, "family.spouse", f.Spouse, 0, 100)
	if f.Marital == "married" && utf8.RuneCountInString(f.Spouse) < 2 {
		p.add("family.spouse", "enter the spouse's name, or choose single")
	}
	f.Bank = text(p, "family.bank", f.Bank, 0, 100)
	if accountRun.MatchString(strings.NewReplacer(" ", "", "-", "", ".", "").Replace(f.Bank)) {
		p.add("family.bank", "write the bank and the last 4 digits, not the account number")
	}
	f.MainSource = text(p, "family.main_source", f.MainSource, 0, 200)
	if f.Dependants == nil {
		f.Dependants = []domain.Dependant{}
	}
	if len(f.Dependants) > 50 {
		p.add("family.dependants", "at most 50")
	}
	for i := range f.Dependants {
		d, path := &f.Dependants[i], fmt.Sprintf("family.dependants[%d].", i)
		id(path+"id", d.ID)
		d.Name = text(p, path+"name", d.Name, 2, 100)
		d.Relation = text(p, path+"relation", d.Relation, 0, 50)
		if d.Born != "" {
			if _, err := time.Parse(domain.DateLayout, d.Born); err != nil {
				p.add(path+"born", "a date, YYYY-MM-DD")
			}
		}
	}

	ws.Instalments.Label = text(p, "instalments.label", ws.Instalments.Label, 0, 100)
	amount(p, "instalments.amount", ws.Instalments.Amount)
	if ws.LastYearAssets != nil {
		amount(p, "last_year_assets", *ws.LastYearAssets)
	}
	ws.AssetNote = text(p, "asset_note", ws.AssetNote, 0, 2000)
	if len(ws.Documents) > 400 {
		p.add("documents", "at most 400 entries")
	}
	docs := map[string]string{}
	for k, v := range ws.Documents {
		if !idRe.MatchString(k) {
			p.add("documents."+k, "unknown item id")
			continue
		}
		docs[k] = text(p, "documents."+k, v, 0, 200)
	}
	ws.Documents = docs
	for k := range ws.Done {
		if !inList(k, domain.Steps) {
			p.add("done."+k, "unknown step")
		}
	}
	checkRules(p, &ws.Rules)
	if len(p) > 0 {
		return ws, &domain.ValidationError{Fields: p}
	}
	return ws, nil
}

func checkRules(p problems, r *domain.Rules) {
	for path, v := range map[string]int64{"rules.untaxed_base": r.UntaxedBase, "rules.untaxed_married": r.UntaxedMarried, "rules.untaxed_per_dependant": r.UntaxedPerDependant, "rules.deductions": r.Deductions} {
		amount(p, path, v)
	}
	if r.MaxDependants < 0 || r.MaxDependants > 10 {
		p.add("rules.max_dependants", "a number from 0 to 10")
	}
	if r.Sources == nil {
		r.Sources = map[string]string{}
	}
	for k, v := range r.Sources {
		if !inList(k, domain.SourceKeys) {
			p.add("rules.sources."+k, "unknown rule group")
			continue
		}
		r.Sources[k] = text(p, "rules.sources."+k, v, 0, 200)
	}
	if len(r.Layers) == 0 {
		p.add("rules.layers", "at least one tax layer is needed")
		return
	}
	if len(r.Layers) > 20 {
		p.add("rules.layers", "at most 20 layers")
		return
	}
	var prev int64
	for i, l := range r.Layers {
		if math.IsNaN(l.Rate) || l.Rate < 0 || l.Rate > 100 || math.Abs(l.Rate*100-math.Round(l.Rate*100)) > 1e-6 {
			p.add("rules.layers", "a rate is a percent from 0 to 100 with at most two decimals")
			return
		}
		last := i == len(r.Layers)-1
		switch {
		case l.UpTo == nil && !last:
			p.add("rules.layers", "layers must grow, and only the last one can have no limit")
			return
		case l.UpTo != nil && last:
			p.add("rules.layers", "the last layer has no upper limit")
			return
		case l.UpTo != nil && (*l.UpTo <= prev || *l.UpTo > maxAmount*1000):
			p.add("rules.layers", "layers must grow, and only the last one can have no limit")
			return
		}
		if l.UpTo != nil {
			prev = *l.UpTo
		}
	}
}
