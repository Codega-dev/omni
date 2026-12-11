package embedqueue

import (
	"context"
	"errors"
	"fmt"
	"log"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"example.com/omni-plugin-search/internal/embed"
)

// Lane states reported by Status.
const (
	StateRunning = "running"
	StateWaiting = "waiting"
	StateBackoff = "backoff"
	StateRefused = "refused"
)

// minBackoffBatch is the smallest failed batch in which "every row failed
// alone" is read as a fault of the endpoint (backoff and retry) rather than
// of the chunks: with fewer rows it is plausible that all of them are bad.
const minBackoffBatch = 4

// Lane is one embedder draining the queue.
type Lane struct {
	Name     string
	Embedder embed.Embedder
	// Batch is how many chunks one claim takes; Concurrency how many
	// goroutines claim in parallel (each holds its own transaction).
	Batch       int
	Concurrency int
	// Reference, when non-nil, is the embedder this lane's vectors must
	// agree with. The lane runs embed.Parity against it before it claims
	// anything and is refused when the mean is below embed.ParityThreshold.
	Reference embed.Embedder
	// Endpoint is only reported in logs and status.
	Endpoint string
}

type laneState struct {
	Lane
	embedded atomic.Int64

	mu         sync.Mutex
	workers    []int32 // per worker: 0 waiting, 1 running, 2 backoff
	refused    bool
	checking   bool
	parityOK   bool
	parityMean float64
	parityMin  float64
	lastErr    string
}

// Queue runs lanes over one Postgres queue.
//
// **invariant:** pool is non-nil; a nil *Queue is valid and its Wake is a no-op.
type Queue struct {
	pool  *pgxpool.Pool
	lanes []*laneState

	// Tunables, exported for tests; New sets the production values.
	Poll          time.Duration
	BackoffMin    time.Duration
	BackoffMax    time.Duration
	ProgressEvery time.Duration

	wakeMu sync.Mutex
	wakeCh chan struct{}
}

// New returns a Queue over pool draining with lanes.
func New(pool *pgxpool.Pool, lanes ...Lane) *Queue {
	q := &Queue{
		pool:          pool,
		Poll:          30 * time.Second,
		BackoffMin:    time.Second,
		BackoffMax:    60 * time.Second,
		ProgressEvery: 5 * time.Minute,
		wakeCh:        make(chan struct{}),
	}
	for _, l := range lanes {
		if l.Batch < 1 {
			l.Batch = 1
		}
		if l.Concurrency < 1 {
			l.Concurrency = 1
		}
		q.lanes = append(q.lanes, &laneState{Lane: l, workers: make([]int32, l.Concurrency)})
	}
	return q
}

// Wake tells idle lanes there may be new pending rows.
func (q *Queue) Wake() {
	if q == nil {
		return
	}
	q.wakeMu.Lock()
	close(q.wakeCh)
	q.wakeCh = make(chan struct{})
	q.wakeMu.Unlock()
}

func (q *Queue) waiter() <-chan struct{} {
	q.wakeMu.Lock()
	defer q.wakeMu.Unlock()
	return q.wakeCh
}

// Run starts every lane and the progress log and blocks until ctx is done.
func (q *Queue) Run(ctx context.Context) {
	var wg sync.WaitGroup
	for _, l := range q.lanes {
		wg.Add(1)
		go func() { defer wg.Done(); q.runLane(ctx, l) }()
	}
	wg.Add(1)
	go func() { defer wg.Done(); q.progress(ctx) }()
	wg.Wait()
}

func (q *Queue) runLane(ctx context.Context, l *laneState) {
	if l.Reference != nil && !q.checkParity(ctx, l) {
		return
	}
	var wg sync.WaitGroup
	for i := 0; i < l.Concurrency; i++ {
		wg.Add(1)
		go func() { defer wg.Done(); q.worker(ctx, l, i) }()
	}
	wg.Wait()
}

// checkParity runs the parity check until it has a verdict. It returns true
// when the lane may run. An unreachable endpoint is retried with backoff; a
// mean below the threshold, or an endpoint that answers wrongly, refuses the
// lane until restart.
func (q *Queue) checkParity(ctx context.Context, l *laneState) bool {
	l.mu.Lock()
	l.checking = true
	l.mu.Unlock()
	backoff := q.BackoffMin
	for {
		mean, min, err := embed.Parity(l.Reference, l.Embedder)
		switch {
		case err == nil && mean >= embed.ParityThreshold:
			l.mu.Lock()
			l.checking, l.parityOK, l.parityMean, l.parityMin = false, true, mean, min
			l.mu.Unlock()
			log.Printf("search embed lane %s (%s): parity mean %.4f min %.4f against the query embedder; running", l.Name, l.Endpoint, mean, min)
			return true
		case err == nil:
			l.mu.Lock()
			l.checking, l.refused, l.parityOK, l.parityMean, l.parityMin = false, true, true, mean, min
			l.lastErr = fmt.Sprintf("refused: parity mean %.4f below %.2f (min %.4f): different vector space (wrong model, pooling or normalization)", mean, embed.ParityThreshold, min)
			msg := l.lastErr
			l.mu.Unlock()
			log.Printf("search embed lane %s (%s): %s", l.Name, l.Endpoint, msg)
			return false
		case errors.Is(err, embed.ErrUnreachable):
			l.setErr(err)
			l.setWorker(0, 2)
			log.Printf("search embed lane %s (%s): parity check: %v; retrying in %s", l.Name, l.Endpoint, err, backoff)
			if !sleep(ctx, backoff) {
				return false
			}
			backoff = min2(backoff*2, q.BackoffMax)
		default:
			l.mu.Lock()
			l.checking, l.refused = false, true
			l.lastErr = "refused: parity check failed: " + err.Error()
			msg := l.lastErr
			l.mu.Unlock()
			log.Printf("search embed lane %s (%s): %s", l.Name, l.Endpoint, msg)
			return false
		}
	}
}

func (q *Queue) worker(ctx context.Context, l *laneState, idx int) {
	backoff := q.BackoffMin
	for ctx.Err() == nil {
		wake := q.waiter()
		l.setWorker(idx, 1)
		n, err := q.step(ctx, l)
		switch {
		case ctx.Err() != nil:
			return
		case err != nil:
			l.setErr(err)
			l.setWorker(idx, 2)
			log.Printf("search embed lane %s: %v; retrying in %s", l.Name, err, backoff)
			if !sleep(ctx, backoff) {
				return
			}
			backoff = min2(backoff*2, q.BackoffMax)
		case n > 0:
			backoff = q.BackoffMin
		default:
			backoff = q.BackoffMin
			l.setWorker(idx, 0)
			t := time.NewTimer(q.Poll)
			select {
			case <-ctx.Done():
			case <-wake:
			case <-t.C:
			}
			t.Stop()
		}
	}
}

type claimed struct {
	repoID, docID string
	idx           int
	input         string
}

const claimSQL = `
	SELECT repo_id, doc_id, chunk_index, embed_input
	  FROM search_chunks
	 WHERE embedding IS NULL AND embed_input IS NOT NULL AND embed_error IS NULL
	 ORDER BY embed_backfill, queued_at
	   FOR UPDATE SKIP LOCKED
	 LIMIT $1`

// step claims, embeds and writes one batch and reports how many rows it took.
// Whatever it returns other than nil, its transaction is rolled back and the
// rows are pending again.
func (q *Queue) step(ctx context.Context, l *laneState) (int, error) {
	tx, err := q.pool.Begin(ctx)
	if err != nil {
		return 0, fmt.Errorf("claim: %w", err)
	}
	defer func() {
		rctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
		defer cancel()
		_ = tx.Rollback(rctx)
	}()

	rows, err := tx.Query(ctx, claimSQL, l.Batch)
	if err != nil {
		return 0, fmt.Errorf("claim: %w", err)
	}
	var batch []claimed
	for rows.Next() {
		var c claimed
		if err := rows.Scan(&c.repoID, &c.docID, &c.idx, &c.input); err != nil {
			rows.Close()
			return 0, fmt.Errorf("claim: %w", err)
		}
		batch = append(batch, c)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return 0, fmt.Errorf("claim: %w", err)
	}
	if len(batch) == 0 {
		return 0, nil
	}

	texts := make([]string, len(batch))
	for i, c := range batch {
		texts[i] = c.input
	}
	vecs, err := embedCtx(ctx, l.Embedder, texts)
	if ctx.Err() != nil {
		return 0, ctx.Err()
	}
	var failed []string // embed_error per row; "" = embedded
	if err != nil {
		if errors.Is(err, embed.ErrUnreachable) {
			return 0, err
		}
		// One bad chunk must not stall the rest: retry the rows alone.
		vecs = make([][]float32, len(batch))
		failed = make([]string, len(batch))
		nfail := 0
		for i := range batch {
			if len(batch) == 1 {
				failed[i] = err.Error()
				nfail++
				continue
			}
			v, rerr := embedCtx(ctx, l.Embedder, texts[i:i+1])
			if ctx.Err() != nil {
				return 0, ctx.Err()
			}
			if rerr != nil {
				if errors.Is(rerr, embed.ErrUnreachable) {
					return 0, rerr
				}
				failed[i] = rerr.Error()
				nfail++
				continue
			}
			vecs[i] = v[0]
		}
		// Every row of a sizeable batch failing alone is the endpoint's
		// fault, not the chunks': leave them pending and back off.
		if nfail == len(batch) && len(batch) >= minBackoffBatch {
			return 0, fmt.Errorf("every chunk of a %d-chunk batch failed: %s", len(batch), failed[0])
		}
	}

	b := &pgx.Batch{}
	ok := 0
	for i, c := range batch {
		if failed != nil && failed[i] != "" {
			b.Queue(`UPDATE search_chunks SET embed_error = $4
			          WHERE repo_id = $1 AND doc_id = $2 AND chunk_index = $3`,
				c.repoID, c.docID, c.idx, failed[i])
			continue
		}
		ok++
		b.Queue(`UPDATE search_chunks SET embedding = $4::halfvec, embed_input = NULL
		          WHERE repo_id = $1 AND doc_id = $2 AND chunk_index = $3`,
			c.repoID, c.docID, c.idx, literal(vecs[i]))
	}
	br := tx.SendBatch(ctx, b)
	for range batch {
		if _, err := br.Exec(); err != nil {
			br.Close()
			return 0, fmt.Errorf("write vectors: %w", err)
		}
	}
	if err := br.Close(); err != nil {
		return 0, fmt.Errorf("write vectors: %w", err)
	}
	if err := tx.Commit(ctx); err != nil {
		return 0, fmt.Errorf("commit: %w", err)
	}
	l.embedded.Add(int64(ok))
	if ok < len(batch) {
		l.setErrText(fmt.Sprintf("%d chunk(s) failed alone and were set aside: %s", len(batch)-ok, firstNonEmpty(failed)))
	}
	return len(batch), nil
}

// embedCtx runs e.Embed but returns as soon as ctx is cancelled; the
// abandoned call finishes in the background and its result is dropped.
func embedCtx(ctx context.Context, e embed.Embedder, texts []string) ([][]float32, error) {
	type result struct {
		v   [][]float32
		err error
	}
	ch := make(chan result, 1)
	go func() {
		v, err := e.Embed(texts)
		if err == nil && len(v) != len(texts) {
			err = fmt.Errorf("embedder returned %d vectors for %d inputs", len(v), len(texts))
		}
		ch <- result{v, err}
	}()
	select {
	case r := <-ch:
		return r.v, r.err
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

func literal(v []float32) string {
	var sb strings.Builder
	sb.WriteByte('[')
	for i, f := range v {
		if i > 0 {
			sb.WriteByte(',')
		}
		sb.WriteString(strconv.FormatFloat(float64(f), 'g', -1, 32))
	}
	sb.WriteByte(']')
	return sb.String()
}

func firstNonEmpty(ss []string) string {
	for _, s := range ss {
		if s != "" {
			return s
		}
	}
	return ""
}

func sleep(ctx context.Context, d time.Duration) bool {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-t.C:
		return true
	}
}

func min2(a, b time.Duration) time.Duration {
	if a < b {
		return a
	}
	return b
}

func (l *laneState) setWorker(i int, s int32) {
	l.mu.Lock()
	l.workers[i] = s
	l.mu.Unlock()
}

func (l *laneState) setErr(err error) { l.setErrText(err.Error()) }

func (l *laneState) setErrText(s string) {
	l.mu.Lock()
	l.lastErr = s
	l.mu.Unlock()
}

// LaneStatus is one lane as search.embed.status reports it.
type LaneStatus struct {
	Name       string   `json:"name"`
	Endpoint   string   `json:"endpoint,omitempty"`
	State      string   `json:"state"`
	ParityMean *float64 `json:"parity_mean,omitempty"`
	ParityMin  *float64 `json:"parity_min,omitempty"`
	Embedded   int64    `json:"embedded"`
	LastError  string   `json:"last_error,omitempty"`
}

// Status is the queue's counts and lanes. No chunk text.
type Status struct {
	Pending         int64        `json:"pending"`
	PendingBackfill int64        `json:"pending_backfill"`
	Failed          int64        `json:"failed"`
	Lanes           []LaneStatus `json:"lanes"`
}

// Status reads the counts from the database and the lanes from memory.
func (q *Queue) Status(ctx context.Context) (Status, error) {
	var st Status
	err := q.pool.QueryRow(ctx, `
		SELECT count(*) FILTER (WHERE embedding IS NULL AND embed_input IS NOT NULL AND embed_error IS NULL),
		       count(*) FILTER (WHERE embedding IS NULL AND embed_input IS NOT NULL AND embed_error IS NULL AND embed_backfill),
		       count(*) FILTER (WHERE embed_error IS NOT NULL)
		  FROM search_chunks`).Scan(&st.Pending, &st.PendingBackfill, &st.Failed)
	if err != nil {
		return st, fmt.Errorf("embed status: %w", err)
	}
	st.Lanes = []LaneStatus{}
	for _, l := range q.lanes {
		l.mu.Lock()
		ls := LaneStatus{Name: l.Name, Endpoint: l.Endpoint, Embedded: l.embedded.Load(), LastError: l.lastErr, State: StateWaiting}
		if l.parityOK {
			m, n := l.parityMean, l.parityMin
			ls.ParityMean, ls.ParityMin = &m, &n
		}
		switch {
		case l.refused:
			ls.State = StateRefused
		default:
			for _, w := range l.workers {
				if w == 2 {
					ls.State = StateBackoff
					break
				}
				if w == 1 {
					ls.State = StateRunning
				}
			}
			if l.checking && ls.State == StateWaiting {
				ls.State = StateRunning
			}
		}
		l.mu.Unlock()
		st.Lanes = append(st.Lanes, ls)
	}
	return st, nil
}

// progress logs one line every ProgressEvery while anything is pending.
func (q *Queue) progress(ctx context.Context) {
	t := time.NewTicker(q.ProgressEvery)
	defer t.Stop()
	last, lastAt := q.embeddedTotal(), time.Now()
	for {
		select {
		case <-ctx.Done():
			return
		case now := <-t.C:
			st, err := q.Status(ctx)
			total := q.embeddedTotal()
			rate := float64(total-last) / now.Sub(lastAt).Seconds()
			last, lastAt = total, now
			if err != nil || st.Pending == 0 {
				continue
			}
			log.Printf("search embed queue: %d pending (%d backfill), %.1f chunks/s", st.Pending, st.PendingBackfill, rate)
		}
	}
}

func (q *Queue) embeddedTotal() int64 {
	var n int64
	for _, l := range q.lanes {
		n += l.embedded.Load()
	}
	return n
}
