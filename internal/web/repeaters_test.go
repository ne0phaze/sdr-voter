package web_test

import (
	"context"
	"encoding/json"
	"net/http"
	"testing"
	"time"

	"github.com/ne0phaze/sdr-voter/internal/config"
	"github.com/ne0phaze/sdr-voter/internal/engine"
	"github.com/ne0phaze/sdr-voter/internal/web"
)

func TestBundledRepeaterDirectoryCoversAll50StatesAndAllStarLinkNodes(t *testing.T) {
	all := web.SearchBundledRepeaters("", "ALL", "all", false, 60)
	if all.TotalDirectory < 20000 {
		t.Fatalf("expected merged AllStarLink + HearHam directory (>= 20,000), got %d", all.TotalDirectory)
	}
	if len(all.States) < 51 {
		t.Fatalf("expected all 50 US states + DC in bundled directory, got %d states: %v", len(all.States), all.States)
	}

	// Verify AllStarLink-only filter includes active + registered RF nodes (>= 10,000)
	aslOnly := web.SearchBundledRepeaters("", "ALL", "all", true, 60)
	if aslOnly.TotalMatched < 10000 {
		t.Fatalf("expected >= 10,000 AllStarLink RF repeaters, got %d", aslOnly.TotalMatched)
	}

	// Verify exact AllStar node number search (generic well-known public node #2462)
	byNode := web.SearchBundledRepeaters("2462", "WA", "2m", true, 10)
	if byNode.Count == 0 || byNode.Results[0].ASLNode != 2462 {
		t.Fatalf("expected AllStarLink node #2462 match, got %+v", byNode)
	}

	// Verify fast search performance across 21,000+ repeaters (< 50 ms even under -race)
	start := time.Now()
	byCity := web.SearchBundledRepeaters("Denver", "CO", "2m", false, 60)
	elapsed := time.Since(start)
	if byCity.Count == 0 {
		t.Fatal("expected Denver CO 2m repeater matches")
	}
	if elapsed > 50*time.Millisecond {
		t.Fatalf("expected fast in-memory search (< 50ms), took %v", elapsed)
	}
}

func TestRepeaterSearchHTTPEndpoint(t *testing.T) {
	cfg := config.Default()
	eng := engine.New("test", cfg)
	defer eng.Stop()

	srv := web.NewServer(eng, "127.0.0.1:0")
	baseURL, err := srv.Start()
	if err != nil {
		t.Fatalf("srv.Start: %v", err)
	}
	defer srv.Shutdown(context.Background())

	resp, err := http.Get(baseURL + "/api/repeaters/search?q=2462&asl=1")
	if err != nil || resp.StatusCode != 200 {
		t.Fatalf("GET /api/repeaters/search failed: err=%v status=%v", err, resp.StatusCode)
	}
	var sr web.RepeaterSearchResult
	if err := json.NewDecoder(resp.Body).Decode(&sr); err != nil {
		t.Fatalf("decode search response: %v", err)
	}
	resp.Body.Close()
	if sr.Count == 0 || sr.Results[0].ASLNode != 2462 || sr.TotalDirectory < 20000 {
		t.Fatalf("unexpected search payload: %+v", sr)
	}
}
