package analysis

import (
	"archive/zip"
	"bytes"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"slices"
	"time"

	"github.com/unreallabsai/unreal-agent/harness/llm"
)

// BundleScope is local picker state. It is intentionally excluded from
// every export. No selector or user-provided label goes into an archive.
type BundleScope struct {
	Kind, ID   string
	Start, End time.Time
}
type bundleRecord struct {
	Actor, Parent, Role, Provider, Model, Effort, Fast string
	Period, OrderedIn, ObservedIn, Attempt, Source     string
	Revision                                           uint64
	Sequence, Turn                                     uint64
	Seconds                                            *float64
	Input, Read, Write, Output                         *int64
	Partial                                            bool
}
type bundleAttempt struct {
	ID, ParentAttempt, Work, Parent, Child, Origin, Outcome, Check, Version string
	Ordered, Finished                                                       *float64
	Judgments                                                               []string
}
type bundlePeriod struct {
	ID, Provider, Model, Effort string
	Fast                        bool
	Start, End                  *float64
}
type bundleRows struct {
	Periods    []bundlePeriod
	Attempts   []bundleAttempt
	Executions []bundleRecord
}
type bundleMetadata struct {
	Version                                                            int
	Scope, Units, Attribution, MissingValues, Privacy                  string
	Partial                                                            bool
	Observed, Missing, Inherited, Excluded, UnknownOrigin, UnknownTime int
	Start, End                                                         *float64
}

func allowed(value string, known ...string) string {
	if slices.Contains(known, value) {
		return value
	}
	return "unknown"
}
func encodeBundle(r Report) ([]byte, error) {
	t := r.orchestrationTree()
	if t == nil || t.Orchestration == nil || len(t.Orchestration.Actors) == 0 {
		return nil, errors.New("no execution history for comparison")
	}
	a := t.Orchestration
	ix := indexTeam(a, t.Work)
	scope := r.BundleScope
	if scope.Kind == "" {
		scope.Kind = "all"
	}
	periods := map[string]bool{}
	attempts := map[string]bool{}
	switch scope.Kind {
	case "all":
	case "time":
		if scope.Start.IsZero() || !scope.End.After(scope.Start) {
			return nil, errors.New("invalid analysis interval")
		}
	case "work":
		if t.Work != nil && scope.ID != "" {
			descendants := map[string][]string{}
			var pending []string
			for _, v := range t.Work.Attempts {
				if v.Attempt == "" {
					continue
				}
				if v.Work == scope.ID {
					pending = append(pending, v.Attempt)
				}
				if v.ParentAttempt != "" {
					descendants[v.ParentAttempt] = append(descendants[v.ParentAttempt], v.Attempt)
				}
			}
			for len(pending) > 0 {
				n := len(pending) - 1
				x := pending[n]
				pending = pending[:n]
				if attempts[x] {
					continue
				}
				attempts[x] = true
				pending = append(pending, descendants[x]...)
			}
		}
		if len(attempts) == 0 {
			return nil, errors.New("selected work unavailable")
		}
	case "order", "observed", "configuration":
		i := slices.IndexFunc(ix.periods, func(x RoleInterval) bool { return x.ID == scope.ID && ix.valid[x.ID] })
		if i < 0 {
			return nil, errors.New("selected main interval unavailable")
		}
		ref := ix.periods[i]
		for _, v := range ix.periods {
			if ix.valid[v.ID] && (v.ID == ref.ID || scope.Kind == "configuration" && v.ModelKey == ref.ModelKey && v.Fast == ref.Fast) {
				periods[v.ID] = true
			}
		}
	default:
		return nil, errors.New("invalid comparison scope")
	}
	// Alias by first appearance inside this file. Do not include source hashes,
	// host names, file paths, account names, absolute times or free text.
	aliases := map[string]map[string]string{}
	alias := func(kind, value string) string {
		if value == "" {
			return ""
		}
		if aliases[kind] == nil {
			aliases[kind] = map[string]string{}
		}
		m := aliases[kind]
		if m[value] == "" {
			m[value] = fmt.Sprintf("%s%d", kind, len(m)+1)
		}
		return m[value]
	}
	seconds := func(at time.Time) *float64 {
		if at.IsZero() || r.At.IsZero() {
			return nil
		}
		return new(at.Sub(r.At).Seconds())
	}
	rows := bundleRows{}
	meta := bundleMetadata{Version: 1, Scope: scope.Kind, Partial: t.Partial || r.Partial || a.MissingActors > 0, Units: "tokens; times in seconds relative to snapshot", Attribution: "One row per recorded execution, including aggregates. Sum executions once. OrderedIn identifies the assigning main, ObservedIn uses the timestamp. Inherited records are excluded.", MissingValues: "Null counters and empty references are unknown. A missing token row lacks input, read or output. Non-read tokens = input - read + output on complete rows only.", Privacy: "File-local aliases. Conversation, code, arguments, paths, account and endpoint identifiers omitted.", Start: seconds(scope.Start), End: seconds(scope.End)}
	used := map[string]bool{}
	include := func(origin, when, attempt string, at time.Time) bool {
		switch scope.Kind {
		case "order", "configuration":
			return periods[origin]
		case "observed":
			return periods[when]
		case "work":
			return attempts[attempt]
		case "time":
			return !at.IsZero() && !at.Before(scope.Start) && !at.After(scope.End)
		}
		return true
	}
	var total int64
	for i, actor := range a.Actors {
		for _, x := range actor.Records {
			if x.Inherited {
				meta.Inherited++
				continue
			}
			origin, when, attempt := ix.attribute(i == 0, actor.ID, x)
			if !include(origin, when, attempt, x.At) {
				meta.Excluded++
				continue
			}
			if origin == "" {
				meta.UnknownOrigin++
			}
			if when == "" {
				meta.UnknownTime++
			}
			if attempt != "" {
				attempts[attempt] = true
			}
			used[origin], used[when] = true, true
			u := x.Usage
			row := bundleRecord{Actor: alias("actor", actor.ID), Parent: alias("actor", actor.Parent), Role: alias("role", actor.Purpose), Revision: actor.PurposeRevision, Provider: alias("service", x.Provider), Model: alias("model", x.Model), Effort: allowed(x.Effort, "low", "medium", "high", "xhigh", "max", "minimal"), Fast: allowed(x.Fast, "on", "off", "true", "false"), Period: alias("period", x.Period), OrderedIn: alias("period", origin), ObservedIn: alias("period", when), Attempt: alias("attempt", attempt), Source: allowed(x.Kind, "request", "response", "activity", "aggregate", "invocation", "batch", "turn"), Sequence: uint64(x.Sequence), Turn: uint64(x.Turn), Seconds: seconds(x.At), Input: knownToken(u, llm.UsageInput, u.Input), Read: knownToken(u, llm.UsageCachedInput, u.CachedInput), Write: knownToken(u, llm.UsageCacheWriteInput, u.CacheWriteInput), Output: knownToken(u, llm.UsageOutput, u.Output), Partial: u.Partial}
			if row.Input == nil || row.Read == nil || row.Output == nil || *row.Input < *row.Read {
				meta.Missing++
			} else {
				meta.Observed++
				total += *row.Input - *row.Read + *row.Output
			}
			rows.Executions = append(rows.Executions, row)
		}
	}
	if t.Work != nil {
		decisions := map[string][]string{}
		for _, j := range t.Work.Judgments {
			if j.Attempt != "" && j.By != "harness" {
				decisions[j.Attempt] = append(decisions[j.Attempt], allowed(j.Decision, "accept", "reject"))
			}
		}
		for _, x := range t.Work.Attempts {
			if !attempts[x.Attempt] && !include(x.OriginInterval, ix.interval(x.Ordered), x.Attempt, x.Ordered) {
				continue
			}
			used[x.OriginInterval] = true
			rows.Attempts = append(rows.Attempts, bundleAttempt{ID: alias("attempt", x.Attempt), ParentAttempt: alias("attempt", x.ParentAttempt), Work: alias("work", x.Work), Parent: alias("actor", x.Parent), Child: alias("actor", x.Child), Origin: alias("period", x.OriginInterval), Outcome: allowed(x.Outcome, "failed", "completed", "canceled", "running"), Check: allowed(x.Check, "passed", "failed", "not_run"), Version: alias("version", x.Version), Ordered: seconds(x.Ordered), Finished: seconds(x.Finished), Judgments: decisions[x.Attempt]})
		}
	}
	for _, x := range ix.periods {
		if !ix.valid[x.ID] || scope.Kind != "all" && !periods[x.ID] && !used[x.ID] {
			continue
		}
		rows.Periods = append(rows.Periods, bundlePeriod{ID: alias("period", x.ID), Provider: alias("service", x.Provider), Model: alias("model", x.Model), Effort: allowed(x.Effort, "low", "medium", "high", "xhigh", "max", "minimal"), Fast: x.Fast, Start: seconds(x.Start), End: seconds(x.End)})
	}
	var b bytes.Buffer
	z := zip.NewWriter(&b)
	put := func(name string, data []byte) error {
		w, err := z.Create(name)
		if err != nil {
			return err
		}
		_, err = w.Write(data)
		return err
	}
	summary := fmt.Sprintf("# 分析結果\n\n範囲 %s ・試行 %d件 ・実行記録 %d件\n\n読取を除くトークン数 %d（計測 %d件、欠測 %d件）\n\n発注元不明 %d件、発生期間不明 %d件。継承分 %d件と範囲外・判定不能 %d件を除外しました。\n\n数値は記録された範囲の合計です。欠測分の消費は分かりません。集計条件は methods.json、明細は details.json を参照してください。\n", scope.Kind, len(rows.Attempts), len(rows.Executions), total, meta.Observed, meta.Missing, meta.UnknownOrigin, meta.UnknownTime, meta.Inherited, meta.Excluded)
	if err := put("summary.md", []byte(summary)); err != nil {
		return nil, err
	}
	for _, file := range []struct {
		name  string
		value any
	}{{"methods.json", meta}, {"details.json", rows}} {
		data, err := json.Marshal(file.value, jsontext.WithIndent("  "))
		if err != nil {
			return nil, err
		}
		if err = put(file.name, data); err != nil {
			return nil, err
		}
	}
	if err := z.Close(); err != nil {
		return nil, err
	}
	return b.Bytes(), nil
}
