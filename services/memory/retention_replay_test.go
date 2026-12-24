//go:build cgo && vfs_sqlite

package memory

import (
	"context"
	"errors"
	"fmt"
	"os"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"
)

type replayQuestion struct {
	text string
	want Fact
}

// Observe the real candidate sets before ranking. Do not run a second
// lookup that could mask a miss in the engine's bounded SQL queries.
type replayTrace struct {
	Tx
	id                  string
	indexed, scanned    bool
	indexTime, scanTime time.Duration
}

func (tr *replayTrace) Query(sql string, args ...any) ([][]string, error) {
	start := time.Now()
	rows, err := tr.Tx.Query(sql, args...)
	elapsed := time.Since(start)
	containsTarget := func(row []string) bool { return row[0] == tr.id }
	switch {
	case strings.Contains(sql, "JOIN m1_words"):
		tr.indexTime = elapsed
		tr.indexed = slices.ContainsFunc(rows, containsTarget)
	case strings.Contains(sql, "AND hot=0"):
		tr.scanTime = elapsed
		tr.scanned = slices.ContainsFunc(rows, containsTarget)
	}
	return rows, err
}

func replayQueries(t *testing.T, f *fixture, phase string, questions []replayQuestion) {
	t.Helper()
	orig := f.read
	defer func() { f.read = orig }()
	var tr replayTrace
	f.read = func(c context.Context, fn func(Tx) error) error {
		return orig(c, func(tx Tx) error { tr.Tx = tx; return fn(&tr) })
	}
	var times, sqlTimes, scanTimes []time.Duration
	var indexed, scanned, hits, cold, coldHits, timeouts, late int
	for i, q := range questions {
		tr = replayTrace{id: q.want.ID}
		req := Query{RequestID: fmt.Sprintf("%s-%d", phase, i), Text: q.text, Limit: 5}
		if q.want.Cold {
			cold++
		}
		c, cancel := context.WithTimeout(ctx, 80*time.Millisecond)
		start := time.Now()
		snap, err := f.Recall(c, f.s, req)
		elapsed := time.Since(start)
		cancel()
		times = append(times, elapsed)
		if tr.indexTime > 0 {
			sqlTimes = append(sqlTimes, tr.indexTime)
		}
		if tr.scanTime > 0 {
			scanTimes = append(scanTimes, tr.scanTime)
		}
		if tr.indexed {
			indexed++
		}
		if tr.scanned {
			scanned++
		}
		if elapsed > 80*time.Millisecond {
			late++
		}
		if errors.Is(err, context.DeadlineExceeded) {
			timeouts++
			continue
		}
		must(t, err)
		if snap.RequestID != req.RequestID || len(snap.Facts) > 5 {
			t.Fatal("invalid recall envelope")
		}
		found := false
		for _, got := range snap.Facts {
			if got.ID != q.want.ID {
				continue
			}
			if found || got != q.want {
				t.Fatalf("%s query %d: duplicate, stale or misattributed evidence", phase, i)
			}
			found = true
			hits++
			if got.Cold {
				coldHits++
			}
		}
		if !found && q.want.Protected {
			t.Errorf("%s: protected evidence missed for query %d", phase, i)
		}
	}
	n := len(questions)
	if indexed+timeouts < n-cold || hits-coldHits+timeouts < n-cold {
		t.Errorf("%s: missing expected hot hits", phase)
	}
	if coldHits != cold {
		t.Errorf("%s: only %d of %d exact cold decision labels reached top 5", phase, coldHits, cold)
	}
	t.Logf("%s n=%d hot_index_hits=%d cold_scan_hits=%d recall@5=%d/%d (%.2f%%) cold_top5=%d/%d timeout=%d over80ms=%d", phase, n, indexed, scanned, hits, n, float64(hits)*100/float64(n), coldHits, cold, timeouts, late)
	for _, m := range []struct {
		label   string
		samples []time.Duration
	}{{"index_sql", sqlTimes}, {"cold_scan_sql", scanTimes}, {"recall", times}} {
		if len(m.samples) < 1000 {
			t.Logf("%s %s n=%d; insufficient for tails", phase, m.label, len(m.samples))
			continue
		}
		slices.Sort(m.samples)
		p := func(q int) time.Duration { return m.samples[(len(m.samples)*q+99)/100-1] }
		t.Logf("%s %s n=%d p50=%v p95=%v p99=%v", phase, m.label, len(m.samples), p(50), p(95), p(99))
	}
}

// Closing the only connection checkpoints the WAL. Compare like-for-like
// file allocation separately from reusable pages and encrypted payload.
func replaySpace(t *testing.T, f *fixture, phase string) {
	t.Helper()
	f.restart(t)
	must(t, f.read(ctx, func(tx Tx) error {
		rows, err := tx.Query("SELECT sqlite_version(),(SELECT count(*) FROM m1_words),sum(length(blob)),(SELECT freelist_count FROM pragma_freelist_count)*(SELECT page_size FROM pragma_page_size) FROM m1_records WHERE state='live'")
		if err != nil {
			return err
		}
		t.Logf("%s sqlite=%s postings=%s encoded_B=%s free_page_B=%s", phase, rows[0][0], rows[0][1], rows[0][2], rows[0][3])
		return nil
	}))
	var size, allocated int64
	for _, suffix := range []string{"", "-wal", "-shm"} {
		st, err := os.Stat(f.path + suffix)
		if suffix != "" && os.IsNotExist(err) {
			continue
		}
		must(t, err)
		size += st.Size()
		allocated += st.Sys().(*syscall.Stat_t).Blocks * 512
	}
	t.Logf("%s db_wal_shm_B=%d allocated_B=%d", phase, size, allocated)
}

func TestSQLiteRetentionReplay(t *testing.T) {
	if os.Getenv("VFS_MEMORY_REPLAY") != "1" {
		t.Skip("set VFS_MEMORY_REPLAY=1 for the 1k SQLite replay")
	}
	f := setup(t)
	write := func(id, source, text string) Fact {
		f.ev.EventID = id
		f.ev.TurnID = "turn-" + id
		f.ev.SourceID = source
		f.ev.Text = text
		facts := f.ingest(t)
		if len(facts) != 1 {
			t.Fatalf("expected one fact from %s", id)
		}
		return facts[0]
	}
	// One required fact per query, even if two independent sources confirm it.
	pin := write("limit", "c", "研发代号只供组内使用，不要写进对外报告。")
	f.now = f.now.Add(120 * 24 * time.Hour)
	f.ev.Final = false
	f.ev.Text = "项目 P 叫小词汇。"
	f.ev.EventID, f.ev.TurnID = "partial", "turn-alias"
	if _, err := f.Ingest(ctx, f.s, f.ev); err != ErrDenied {
		t.Fatal("partial accepted")
	}
	f.ev.Final = true
	f.ev.Revision++
	alias := write("alias", "a", "项目 P 叫小刺猬，组内简称刺猬。")
	edit := f.ev
	edit.EventID, edit.TurnID, edit.Text = "edit", "edited", "小刺猬只在研发组用"
	corrected, err := f.Correct(ctx, f.s, Correction{RequestID: "fix", FactID: alias.ID, ExpectedVersion: alias.Version, Value: edit.Text, Event: edit})
	must(t, err)
	qs := []replayQuestion{{"对外能写代号吗", pin}, {"刺猬能公开吗", corrected}}
	for i := 0; i < 998; i++ {
		text := fmt.Sprintf("我决定采用青竹%03d作主题%03d。", i, i)
		write(fmt.Sprintf("a%d", i), "a", text)
		fact := write(fmt.Sprintf("b%d", i), "b", text)
		qs = append(qs, replayQuestion{fmt.Sprintf("主题%03d选了什么？", i), fact})
	}
	replaySpace(t, f, "hot")
	replayQueries(t, f, "hot", qs)
	stats, err := f.Compact(ctx, f.s, 1000)
	must(t, err)
	if stats.Protected != 2 || stats.Expired != 0 || stats.Hot != 650 || stats.Cold != 350 {
		t.Fatal(stats)
	}
	t.Logf("day=120 compact=%+v", stats)
	replaySpace(t, f, "compact")
	all, err := f.Inspect(ctx, f.s)
	must(t, err)
	cold := make(map[string]bool)
	for _, fact := range all {
		cold[fact.ID] = fact.Cold
	}
	if len(cold) != len(qs) || cold[pin.ID] || cold[corrected.ID] {
		t.Fatal("lost or cooled protected evidence")
	}
	for i := range qs {
		isCold, present := cold[qs[i].want.ID]
		if !present {
			t.Fatalf("missing record %d", i)
		}
		qs[i].want.Cold = isCold
	}
	replayQueries(t, f, "compact", qs)
	restored := 0
	start := time.Now()
	for i, q := range qs {
		if !q.want.Cold {
			continue
		}
		must(t, f.Warm(ctx, f.s, q.want.ID))
		qs[i].want.Cold = false
		restored++
	}
	t.Logf("explicit_warm n=%d total=%v", restored, time.Since(start))
	if restored != stats.Cold {
		t.Fatal("unaccounted cold facts")
	}
	replaySpace(t, f, "warm")
	replayQueries(t, f, "warm", qs)

	// Explicit erasure must win over restoration by an old cold handle,
	// even after restarting and replaying the source with a new event ID.
	_, err = f.Compact(ctx, f.s, 1000)
	must(t, err)
	all, err = f.Inspect(ctx, f.s)
	must(t, err)
	idx := slices.IndexFunc(all, func(v Fact) bool { return v.Cold })
	if idx < 0 {
		t.Fatal("no cold record")
	}
	old := all[idx]
	must(t, f.Forget(ctx, f.s, Deletion{RequestID: "forget", FactID: old.ID, ExpectedVersion: old.Version}))
	f.restart(t)
	if err := f.Warm(ctx, f.s, old.ID); err != ErrDenied {
		t.Fatal("stale cold handle allowed", err)
	}
	f.ev.EventID, f.ev.TurnID, f.ev.Text = "replay", "new-turn", old.Evidence
	if len(f.ingest(t)) != 0 {
		t.Fatal("replayed erased evidence")
	}
	if slices.ContainsFunc(f.recall(t, old.Key).Facts, func(v Fact) bool { return v.ID == old.ID }) {
		t.Fatal("erased evidence retrieved")
	}
	t.Log("withdrawn cold handle denied after restart; fresh event ID did not revive fact")
}
