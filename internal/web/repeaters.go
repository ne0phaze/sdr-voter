package web

import (
	"bytes"
	"compress/gzip"
	_ "embed"
	"encoding/json"
	"fmt"
	"sort"
	"strings"
	"sync"
)

//go:embed static/repeaters.json.gz
var bundledRepeatersGZ []byte

// RepeaterEntry describes a single amateur radio FM repeater in the offline US directory
// (merged from active AllStarLink node directories and the HearHam repeater JSON API).
type RepeaterEntry struct {
	Callsign  string  `json:"callsign"`
	State     string  `json:"state"`
	City      string  `json:"city"`
	OutputMHz float64 `json:"output_mhz"`
	InputMHz  float64 `json:"input_mhz"`
	PLHz      float64 `json:"pl_hz"`
	Band      string  `json:"band"`
	ASLNode   int     `json:"asl_node,omitempty"`
	Notes     string  `json:"notes,omitempty"`
}

type indexedRepeater struct {
	entry     RepeaterEntry
	callLower string
	nodeStr   string
	stateUp   string
	bandLower string
	searchKey string
}

var (
	bundledOnce      sync.Once
	bundledIndexed   []indexedRepeater
	bundledStates    []string
	bundledLoadError error
)

func loadBundledRepeaters() ([]indexedRepeater, []string) {
	bundledOnce.Do(func() {
		gr, err := gzip.NewReader(bytes.NewReader(bundledRepeatersGZ))
		if err != nil {
			bundledLoadError = err
			return
		}
		defer gr.Close()

		var list []RepeaterEntry
		if err := json.NewDecoder(gr).Decode(&list); err != nil {
			bundledLoadError = err
			return
		}

		stateSet := make(map[string]struct{}, 55)
		idx := make([]indexedRepeater, len(list))
		for i, r := range list {
			st := strings.ToUpper(r.State)
			if st != "" {
				stateSet[st] = struct{}{}
			}
			callLow := strings.ToLower(r.Callsign)
			bandLow := strings.ToLower(r.Band)
			nodeStr := ""
			if r.ASLNode > 0 {
				nodeStr = fmt.Sprintf("%d", r.ASLNode)
			}
			key := strings.ToLower(fmt.Sprintf("%s %s %s %s %.4f %.4f %.1f %s %s",
				r.Callsign, nodeStr, r.State, r.City, r.OutputMHz, r.InputMHz, r.PLHz, r.Band, r.Notes))
			idx[i] = indexedRepeater{
				entry:     r,
				callLower: callLow,
				nodeStr:   nodeStr,
				stateUp:   st,
				bandLower: bandLow,
				searchKey: key,
			}
		}
		bundledIndexed = idx
		for st := range stateSet {
			bundledStates = append(bundledStates, st)
		}
		sort.Strings(bundledStates)
	})
	return bundledIndexed, bundledStates
}

// RepeaterSearchResult holds filtered matches plus directory summary metadata.
type RepeaterSearchResult struct {
	Results        []RepeaterEntry `json:"results"`
	States         []string        `json:"states"`
	Count          int             `json:"count"`
	TotalMatched   int             `json:"total_matched"`
	TotalDirectory int             `json:"total_directory"`
}

// SearchBundledRepeaters filters the embedded ~11,750-entry US FM repeater directory in-memory
// by AllStar node #, callsign, city, state, frequency, PL tone, or notes.
// Pass bandFilter="asl" or aslOnly=true to filter strictly to active AllStarLink-connected repeaters.
func SearchBundledRepeaters(query, stateFilter, bandFilter string, aslOnly bool, limit int) RepeaterSearchResult {
	all, states := loadBundledRepeaters()
	if limit <= 0 || limit > 200 {
		limit = 60
	}
	q := strings.ToLower(strings.TrimSpace(query))
	st := strings.ToUpper(strings.TrimSpace(stateFilter))
	band := strings.ToLower(strings.TrimSpace(bandFilter))
	tokens := strings.Fields(q)

	primary := make([]RepeaterEntry, 0, limit)
	secondary := make([]RepeaterEntry, 0, limit)
	totalMatched := 0

	for i := range all {
		item := &all[i]
		if aslOnly && item.entry.ASLNode == 0 {
			continue
		}
		if st != "" && st != "ALL" && item.stateUp != st {
			continue
		}
		if band != "" && band != "all" && item.bandLower != band {
			continue
		}
		if len(tokens) > 0 {
			matched := true
			for _, tok := range tokens {
				if !strings.Contains(item.searchKey, tok) {
					matched = false
					break
				}
			}
			if !matched {
				continue
			}
		}
		totalMatched++
		if len(tokens) > 0 && (strings.HasPrefix(item.callLower, tokens[0]) || (item.nodeStr != "" && item.nodeStr == tokens[0])) {
			if len(primary) < limit {
				primary = append(primary, item.entry)
			}
		} else if len(secondary) < limit {
			secondary = append(secondary, item.entry)
		}
	}

	out := primary
	if rem := limit - len(out); rem > 0 {
		if len(secondary) > rem {
			secondary = secondary[:rem]
		}
		out = append(out, secondary...)
	}

	return RepeaterSearchResult{
		Results:        out,
		States:         states,
		Count:          len(out),
		TotalMatched:   totalMatched,
		TotalDirectory: len(all),
	}
}
