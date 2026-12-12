package history

import (
	"context"
	"path/filepath"
	"slices"
	"testing"
)

func TestHistoryFinishTraces(t *testing.T) {
	ctx := context.Background()
	store := openTestStore(t, filepath.Join(t.TempDir(), "history.db"))
	type finish struct {
		status string
		bytes  int64
		valid  bool
	}
	actions := []finish{
		{"success", 2, true}, {"failed", 1, true}, {"canceled", 0, true},
		{"running", 0, false}, {"success", -1, false},
	}
	for _, first := range actions {
		for _, second := range actions {
			for _, third := range actions {
				id, err := store.Begin(ctx, Record{Source: "src", Destination: "dst"})
				if err != nil {
					t.Fatal(err)
				}
				status, size, message := "running", int64(0), ""
				previous, err := store.Get(ctx, id)
				if err != nil {
					t.Fatal(err)
				}
				for i, action := range []finish{first, second, third} {
					text := string(rune('a' + i))
					allowed := action.valid && status == "running"
					err := store.Finish(ctx, id, action.bytes, action.status, text)
					if (err == nil) != allowed {
						t.Fatalf("step %d: %s -> %+v: accepted=%v, want %v", i, status, action, err == nil, allowed)
					}
					if allowed {
						status, size, message = action.status, action.bytes, text
					}
					got, err := store.Get(ctx, id)
					if err != nil || got.Status != status || got.Bytes != size || got.Error != message ||
						(got.FinishedAt.IsZero() != (status == "running")) ||
						(!allowed && !got.FinishedAt.Equal(previous.FinishedAt)) {
						t.Fatalf("step %d: wrote %+v, want status=%q bytes=%d error=%q: %v", i, got, status, size, message, err)
					}
					previous = got
				}
			}
		}
	}
}

func TestHistoryFinishHasOneWinnerAcrossHandles(t *testing.T) {
	ctx := context.Background()
	db := filepath.Join(t.TempDir(), "history.db")
	handles := []*Store{openTestStore(t, db), openTestStore(t, db), openTestStore(t, db)}
	statuses := []string{"success", "failed", "canceled"}
	for range 12 {
		id, err := handles[0].Begin(ctx, Record{Source: "src", Destination: "dst"})
		if err != nil {
			t.Fatal(err)
		}
		type result struct {
			index int
			err   error
		}
		results := make(chan result, len(handles))
		start := make(chan struct{})
		for i, handle := range handles {
			go func() {
				<-start
				results <- result{i, handle.Finish(ctx, id, int64(i), statuses[i], statuses[i])}
			}()
		}
		close(start)
		winner := -1
		for range handles {
			r := <-results
			if r.err == nil {
				if winner != -1 {
					t.Fatalf("record %d finished more than once", id)
				}
				winner = r.index
			}
		}
		if winner == -1 {
			t.Fatalf("record %d never finished", id)
		}
		got, err := handles[0].Get(ctx, id)
		if err != nil || got.Status != statuses[winner] || got.Bytes != int64(winner) || got.Error != statuses[winner] {
			t.Fatalf("winner %d: got %+v: %v", winner, got, err)
		}
	}
}

func TestHistoryConnectionFilterUsesCharacterPrefixes(t *testing.T) {
	ctx := context.Background()
	store := openTestStore(t, filepath.Join(t.TempDir(), "history.db"))
	for _, name := range []string{"plain", "é", "北京", "a界", "🦊", "e\u0301"} {
		begin := func(source, destination string) int64 {
			t.Helper()
			id, err := store.Begin(ctx, Record{Source: source, Destination: destination})
			if err != nil {
				t.Fatal(err)
			}
			return id
		}
		source := begin(name+":/a", "/local")
		dest := begin("/local", name+":/b")
		begin(name+"-other:/a", "/local")
		begin("/local/"+name+":/a", "/local")
		rows, err := store.SearchFiltered(ctx, "", 100, SearchOptions{Connection: name})
		var ids []int64
		for _, row := range rows {
			ids = append(ids, row.ID)
		}
		if err != nil || !slices.Equal(ids, []int64{dest, source}) {
			t.Fatalf("%q: got %v, want [%d %d]: %v", name, ids, dest, source, err)
		}
	}
}

func BenchmarkFindLastFailure(b *testing.B) {
	s, err := Open(filepath.Join(b.TempDir(), "history.db"))
	if err != nil {
		b.Fatal(err)
	}
	defer s.Close()
	_, err = s.db.Exec(`WITH RECURSIVE seq(n) AS (
		VALUES(1) UNION ALL SELECT n+1 FROM seq WHERE n<100000
	) INSERT INTO copy_history(source,destination,cwd,config_path,known_hosts,key_path,force,started_at,finished_at,status,search_paths)
	SELECT 'a','b','','','','',0,n,n+1,CASE WHEN n=1 THEN 'failed' ELSE 'success' END,'a' FROM seq`)
	if err != nil {
		b.Fatal(err)
	}
	for b.Loop() {
		got, err := s.SearchFiltered(b.Context(), "", 1, SearchOptions{Status: "failed"})
		if err != nil || len(got) != 1 || got[0].ID != 1 {
			b.Fatalf("got %v, %v", got, err)
		}
	}
}

func TestStatusSearchMatchesUnfilteredOrder(t *testing.T) {
	ctx := t.Context()
	s := openTestStore(t, filepath.Join(t.TempDir(), "history.db"))
	statuses := []string{"failed", "success", "running", "canceled"}
	for i := range 16 {
		id, err := s.Begin(ctx, Record{Source: "src", Destination: "dst"})
		if err != nil {
			t.Fatal(err)
		}
		if status := statuses[i%len(statuses)]; status != "running" {
			if err := s.Finish(ctx, id, 0, status, ""); err != nil {
				t.Fatal(err)
			}
		}
	}
	all, err := s.Search(ctx, "", 100)
	if err != nil || len(all) != 16 {
		t.Fatalf("rows=%d err=%v", len(all), err)
	}
	for _, status := range statuses {
		var want []int64
		for _, r := range all {
			if r.Status == status {
				want = append(want, r.ID)
			}
		}
		for limit := 1; limit <= len(want)+1; limit++ {
			rows, err := s.SearchFiltered(ctx, "", limit, SearchOptions{Status: status})
			var got []int64
			for _, r := range rows {
				got = append(got, r.ID)
			}
			if err != nil || !slices.Equal(got, want[:min(limit, len(want))]) {
				t.Fatalf("%s limit %d got %v from %v: %v", status, limit, got, want, err)
			}
		}
	}
}
