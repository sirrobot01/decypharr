package reader

import (
	"context"
	"errors"
	"fmt"
	"math/bits"
	"sync"
	"sync/atomic"
	"time"

	"github.com/rs/zerolog"
	appconfig "github.com/sirrobot01/decypharr/internal/config"
	"github.com/sirrobot01/decypharr/internal/nntp"
)

// SegmentFetcher deduplicates downloads and submits them to the shared scheduler.
type SegmentFetcher struct {
	client *nntp.Client
	cache  *SegmentCache
	config Config
	logger zerolog.Logger
	stats  *ReaderStats

	// Request deduplication
	inFlight   map[int]*fetchPromise
	inFlightMu sync.Mutex

	// Background prefetch
	scheduler      *FetchScheduler
	ownedScheduler bool
	queue          *prefetchQueue
	prefetchQueued []atomic.Uint64 // one deduplication bit per segment
	prefetchGen    atomic.Uint64
	// prefetchCtx ends when StopPrefetch cancels the read-ahead in flight.
	prefetchMu     sync.Mutex
	prefetchCtx    context.Context
	prefetchCancel context.CancelFunc
	taskMu         sync.Mutex
	taskWg         sync.WaitGroup
	closing        bool

	// Lifecycle
	ctx    context.Context
	cancel context.CancelFunc
}

// fetchPromise allows multiple goroutines to wait for the same segment download.
type fetchPromise struct {
	done chan struct{}
	err  error
}

type prefetchClaim struct {
	segIdx  int
	promise *fetchPromise
}

// NewSegmentFetcher creates a new segment fetcher.
func NewSegmentFetcher(
	ctx context.Context,
	client *nntp.Client,
	cache *SegmentCache,
	config Config,
	stats *ReaderStats,
	logger zerolog.Logger,
) *SegmentFetcher {
	ctx, cancel := context.WithCancel(ctx)
	config.BodyPipelineDepth = appconfig.NormalizeBodyPipelineDepth(config.BodyPipelineDepth)

	maxConns := config.MaxConnections
	if maxConns < 1 {
		maxConns = 8
	}

	sf := &SegmentFetcher{
		client:   client,
		cache:    cache,
		config:   config,
		logger:   logger.With().Str("component", "fetcher").Logger(),
		stats:    stats,
		inFlight: make(map[int]*fetchPromise),
		// A packed bitmap avoids per-segment goroutines and large bool arrays.
		prefetchQueued: make([]atomic.Uint64, (cache.SegmentCount()+63)/64),
		ctx:            ctx,
		cancel:         cancel,
	}
	sf.scheduler = config.Scheduler
	if sf.scheduler == nil {
		workers := maxConns
		if client == nil {
			workers = 0
		}
		sf.scheduler = NewFetchScheduler(workers)
		sf.ownedScheduler = true
	}
	sf.queue = sf.scheduler.newQueue(sf.lead)
	sf.prefetchCtx, sf.prefetchCancel = context.WithCancel(ctx)

	return sf
}

// Missing-article limits. A gap inside them is served as zeros, and a player
// shows a short glitch and continues. Past them the file is broken, and the
// read fails so that the release is grabbed again.
const (
	// maxHoleRun is the most missing segments in a row.
	maxHoleRun = 4
	// maxHoles is the most missing segments in one file.
	maxHoles = 64
	// maxHolePercent is the most of the file's bytes that may be missing.
	maxHolePercent = 2
	// holeEdgeBytes at the head and the tail are never filled. Containers
	// keep their headers and indexes there, and a media scanner must get a
	// clean error, not zeros.
	holeEdgeBytes = 8 << 20
)

// fillHole serves a segment that no provider has as zeros, if the gap stays
// inside the missing-article limits. It reports whether it filled the
// segment. Streams carry only plain files and stored archives, so the zeros
// reach the player as they are; an encrypted stream loses one more cipher
// block.
func (sf *SegmentFetcher) fillHole(segIdx int, err error) bool {
	if !nntp.IsArticleNotFoundError(err) {
		return false
	}
	sc := sf.cache
	off, size, total := sc.SegmentOffset(segIdx), sc.SegmentDataSize(segIdx), sc.TotalSize()
	if off < holeEdgeBytes || off+size > total-holeEdgeBytes {
		return false
	}

	sc.holeMu.Lock()
	run := 1
	for i := segIdx - 1; sc.holes[i]; i-- {
		run++
	}
	for i := segIdx + 1; sc.holes[i]; i++ {
		run++
	}
	fits := !sc.holes[segIdx] && run <= maxHoleRun && len(sc.holes) < maxHoles &&
		(sc.holeBytes+size)*100 <= total*maxHolePercent
	if fits {
		if sc.holes == nil {
			sc.holes = make(map[int]bool)
		}
		sc.holes[segIdx] = true
		sc.holeBytes += size
	}
	holes := len(sc.holes)
	sc.holeMu.Unlock()
	if !fits {
		return false
	}

	writer := sc.StreamWriter(segIdx)
	if writer == nil {
		return false
	}
	// The writer takes a decoded article and skips its yEnc data start.
	if _, werr := writer.Write(make([]byte, sc.segments[segIdx].SegmentDataStart+size)); werr != nil {
		writer.Discard()
		return false
	}
	writer.Finalize()
	sf.stats.FilledHoles.Add(1)
	sf.logger.Warn().Err(err).
		Int("segment", segIdx).
		Int64("offset", off).
		Int("holes", holes).
		Msg("Article missing on all providers; serving zeros")
	return true
}

// defaultConsumeRate stands in for the consume rate of a reader that has not
// read for a full measurement period yet: about a 1080p stream.
const defaultConsumeRate = 2 << 20

// lead reports how long the player takes to reach segIdx. It uses the
// position and rate that a cache above reports, and else the slowest
// consumer and its consume rate. The scheduler calls it under its lock, so it
// must stay lock-free.
func (sf *SegmentFetcher) lead(segIdx int) time.Duration {
	pos, rate := sf.cache.playPos.Load(), sf.cache.playRate.Load()
	if pos <= 0 {
		pos = sf.cache.consumedFloor.Load()
	}
	if rate <= 0 {
		rate = sf.cache.consumeRate.Load()
	}
	if rate <= 0 {
		rate = defaultConsumeRate
	}
	ahead := max(sf.cache.SegmentOffset(segIdx)-pos, 0)
	return time.Duration(float64(ahead) / float64(rate) * float64(time.Second))
}

// Fetch schedules a foreground download and waits for it. Provider concurrency
// is shared across readers, so opening more files cannot multiply workers.
func (sf *SegmentFetcher) Fetch(ctx context.Context, segIdx int) error {
	return sf.scheduleAndWait(ctx, priorityDemand, func() error {
		return sf.fetchWithRetryDirect(sf.ctx, segIdx, nntp.WorkloadStreamDemand)
	})
}

func (sf *SegmentFetcher) scheduleAndWait(ctx context.Context, priority fetchPriority, run func() error) error {
	return sf.waitScheduled(ctx, sf.schedule(ctx, priority, run))
}

func (sf *SegmentFetcher) schedule(ctx context.Context, priority fetchPriority, run func() error) <-chan error {
	if ctx == nil {
		ctx = context.Background()
	}
	done := make(chan error, 1)
	if sf.scheduler.workers == 0 && priority == priorityDemand {
		done <- run()
		return done
	}
	if !sf.submit(priority, 0, func() { done <- run() }, func() { done <- ErrCacheClosed }) {
		if err := ctx.Err(); err != nil {
			done <- err
		} else if err := sf.ctx.Err(); err != nil {
			done <- err
		} else {
			done <- ErrCacheClosed
		}
	}
	return done
}

func (sf *SegmentFetcher) waitScheduled(ctx context.Context, done <-chan error) error {
	if ctx == nil {
		ctx = context.Background()
	}
	select {
	case err := <-done:
		return err
	case <-ctx.Done():
		return ctx.Err()
	case <-sf.ctx.Done():
		return sf.ctx.Err()
	}
}

// submit hands work to the scheduler. seg orders read-ahead within this
// reader's queue; demand and probe work ignore it.
func (sf *SegmentFetcher) submit(priority fetchPriority, seg int, run, drop func()) bool {
	sf.taskMu.Lock()
	if sf.closing {
		sf.taskMu.Unlock()
		return false
	}
	sf.taskWg.Add(1)
	sf.taskMu.Unlock()

	task := scheduledFetch{
		run: func() {
			defer sf.taskWg.Done()
			run()
		},
		drop: func() {
			defer sf.taskWg.Done()
			if drop != nil {
				drop()
			}
		},
		seg: seg,
	}
	var ok bool
	if priority == priorityPrefetch {
		ok = sf.scheduler.submitPrefetch(sf.queue, task)
	} else {
		ok = sf.scheduler.submitDemand(task)
	}
	if !ok {
		sf.taskWg.Done()
	}
	return ok
}

// fetchDirect performs one deduplicated fetch inside a scheduler worker.
func (sf *SegmentFetcher) fetchDirect(ctx context.Context, segIdx int, workload nntp.Workload) error {
	// Fast path: already cached, or wait until an extent eviction completes.
	for {
		state := sf.cache.GetState(segIdx)
		if state == StateEvicting {
			if err := sf.cache.WaitForEvictionRelease(ctx, segIdx); err != nil {
				return err
			}
			continue // slot is Empty now; re-evaluate
		}
		switch state {
		case StateOnDisk:
			return nil
		case StateFailed:
			return sf.cache.GetError(segIdx)
		}
		break
	}

	// Check if someone else is already fetching
	sf.inFlightMu.Lock()
	if promise, ok := sf.inFlight[segIdx]; ok {
		sf.inFlightMu.Unlock()
		// Wait for existing fetch
		select {
		case <-promise.done:
			return promise.err
		case <-ctx.Done():
			return ctx.Err()
		case <-sf.ctx.Done():
			return sf.ctx.Err()
		}
	}

	// We're the first - create promise
	promise := &fetchPromise{done: make(chan struct{})}
	sf.inFlight[segIdx] = promise
	sf.inFlightMu.Unlock()

	// Actually fetch
	err := sf.doFetch(ctx, segIdx, workload)
	promise.err = err
	close(promise.done)

	// Cleanup
	sf.inFlightMu.Lock()
	delete(sf.inFlight, segIdx)
	sf.inFlightMu.Unlock()

	return err
}

// doFetch performs the actual NNTP download.
func (sf *SegmentFetcher) doFetch(ctx context.Context, segIdx int, workload nntp.Workload) error {
	return sf.doFetchAttempt(ctx, segIdx, workload, 0)
}

// doFetchRestarts bounds how many times a single doFetch may restart because
// another party held the slot and then lost it (a cancelled fetch, or an
// eviction landing between the state check and the claim). Each restart does
// real work, so this only stops a pathological loop.
const doFetchRestarts = 4

func (sf *SegmentFetcher) doFetchAttempt(ctx context.Context, segIdx int, workload nntp.Workload, restarts int) error {
	seg := sf.cache.GetSegment(segIdx)
	if seg == nil {
		return ErrSegmentNotFound
	}
	if restarts > doFetchRestarts {
		return fmt.Errorf("segment %d: slot contended after %d restarts", segIdx, restarts)
	}

	// Try to mark as fetching (atomic transition Empty -> Fetching)
	if !sf.cache.MarkFetching(segIdx) {
		// Someone else is fetching or it's already cached
		state := sf.cache.GetState(segIdx)
		switch state {
		case StateOnDisk:
			return nil
		case StateFailed:
			return sf.cache.GetError(segIdx)
		case StateFetching:
			// Wait for the other fetcher. If it released the slot (cancel)
			// or the segment was dropped right after it landed, the wait
			// reports ErrSegmentEvicted rather than blocking on an event
			// that is no longer coming — retry the fetch ourselves.
			err := sf.cache.WaitForSegment(ctx, segIdx)
			if errors.Is(err, ErrSegmentEvicted) {
				return sf.doFetchAttempt(ctx, segIdx, workload, restarts+1)
			}
			return err
		case StateEvicting:
			if err := sf.cache.WaitForEvictionRelease(ctx, segIdx); err != nil {
				return err
			}
			return sf.doFetchAttempt(ctx, segIdx, workload, restarts+1)
		}
	}

	messageID := seg.MessageID

	// There is no total deadline: on a slow provider one article can take
	// longer than any fixed budget, and the wait for a connection is not
	// transfer time. The connection closes a body read that stops making
	// progress (nntp StreamBodyTimeout).

	// ExecuteWithFailover already retries across configured providers.
	err := sf.client.ExecuteWithFailover(ctx, workload, func(conn *nntp.Connection) error {
		stopCancel := context.AfterFunc(ctx, func() {
			_ = conn.Close()
		})
		defer stopCancel()

		writer := sf.cache.StreamWriter(segIdx)
		if writer == nil {
			return ErrCacheClosed
		}

		var n int64
		var err error
		if sf.cache.memoryMode {
			var decoded []byte
			decoded, err = conn.DecodeBodyWithBuffer(messageID, writer)
			if err == nil {
				n, err = writer.Adopt(decoded)
			}
		} else {
			n, err = conn.StreamBody(messageID, writer)
		}
		if err != nil {
			writer.Discard()
			if ctxErr := ctx.Err(); ctxErr != nil {
				return ctxErr
			}
			return err
		}
		if ctxErr := ctx.Err(); ctxErr != nil {
			writer.Discard()
			return ctxErr
		}

		// Treat zero-byte articles as missing — the article exists on the
		// server but its body is empty/corrupted after yEnc decoding.
		if n == 0 {
			writer.Discard()
			return &nntp.Error{
				Type:    nntp.ErrorTypeArticleNotFound,
				Message: "article produced no data after decoding",
			}
		}

		// Commit (updates cache state to StateOnDisk).
		writer.Finalize()

		return nil
	})

	if err != nil {
		sf.stats.DownloadErrors.Add(1)
		if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
			sf.cache.ReleaseFetching(segIdx)
			return err
		}
		if sf.fillHole(segIdx, err) {
			return nil
		}
		sf.cache.MarkFailed(segIdx, err)
		return err
	}

	sf.stats.Downloads.Add(1)
	return nil
}

func (sf *SegmentFetcher) markPrefetchQueued(segIdx int) bool {
	if segIdx < 0 || segIdx >= sf.cache.SegmentCount() {
		return false
	}
	word := &sf.prefetchQueued[segIdx>>6]
	mask := uint64(1) << uint(segIdx&63)
	for {
		old := word.Load()
		if old&mask != 0 {
			return false
		}
		if word.CompareAndSwap(old, old|mask) {
			return true
		}
	}
}

func (sf *SegmentFetcher) clearPrefetchQueued(segIdx int) {
	if segIdx < 0 || segIdx >= sf.cache.SegmentCount() {
		return
	}
	word := &sf.prefetchQueued[segIdx>>6]
	mask := uint64(1) << uint(segIdx&63)
	word.And(^mask)
}

// QueuePrefetch submits speculative work without creating a per-file worker.
func (sf *SegmentFetcher) QueuePrefetch(segIdx int) {
	sf.queueSpeculativeBatch(segIdx, segIdx, priorityPrefetch)
}

func (sf *SegmentFetcher) QueueProbe(segIdx int) {
	if sf.scheduler.workers > 1 {
		sf.queueSpeculativeBatch(segIdx, segIdx, priorityProbe)
	}
}

func (sf *SegmentFetcher) QueueProbeRange(startSeg, endSeg int) {
	if sf.scheduler.workers <= 1 {
		return
	}
	sf.queueSpeculativeRange(startSeg, endSeg, priorityProbe)
}

func (sf *SegmentFetcher) queueSpeculativeRange(startSeg, endSeg int, priority fetchPriority) {
	segmentCount := endSeg - startSeg + 1
	singleCount := sf.streamBodyPipelineSingleCount(segmentCount, priority)
	for segIdx := startSeg; segIdx < startSeg+singleCount; segIdx++ {
		sf.queueSpeculativeBatch(segIdx, segIdx, priority)
	}
	depth := sf.config.BodyPipelineDepth
	for start := startSeg + singleCount; start <= endSeg; start += depth {
		sf.queueSpeculativeBatch(start, min(start+depth-1, endSeg), priority)
	}
}

func (sf *SegmentFetcher) streamBodyPipelineSingleCount(segmentCount int, priority fetchPriority) int {
	depth := sf.config.BodyPipelineDepth
	if segmentCount <= 1 || sf.scheduler.workers <= 1 || depth <= 1 {
		return max(segmentCount, 0)
	}
	availableWorkers := sf.scheduler.workers
	if priority == priorityPrefetch {
		availableWorkers-- // one scheduler worker is reserved for demand
	}
	if segmentCount >= availableWorkers*depth {
		return 0 // every worker can start with a pipeline
	}
	if segmentCount > availableWorkers+1 {
		// Fill every usable worker with a single article first, then pipeline
		// the tail without sacrificing initial connection parallelism.
		return availableWorkers
	}
	return segmentCount
}

func (sf *SegmentFetcher) queueSpeculativeBatch(startSeg, endSeg int, priority fetchPriority) {
	var batchStorage [appconfig.MaxBodyPipelineDepth]int
	batchLen := 0
	for segIdx := startSeg; segIdx <= endSeg; segIdx++ {
		state := sf.cache.GetState(segIdx)
		if state == StateOnDisk || state == StateFetching || !sf.markPrefetchQueued(segIdx) {
			continue
		}
		batchStorage[batchLen] = segIdx
		batchLen++
	}
	if batchLen == 0 {
		return
	}
	batch := batchStorage[:batchLen]
	gen := sf.prefetchGen.Load()
	sf.prefetchMu.Lock()
	ctx := sf.prefetchCtx
	sf.prefetchMu.Unlock()
	if !sf.submit(priority, batch[0], func() {
		if gen != sf.prefetchGen.Load() {
			return
		}
		defer func() {
			if gen == sf.prefetchGen.Load() {
				for _, segIdx := range batch {
					sf.clearPrefetchQueued(segIdx)
				}
			}
		}()
		sf.prefetchBatch(ctx, batch)
	}, func() {
		if gen == sf.prefetchGen.Load() {
			for _, segIdx := range batch {
				sf.clearPrefetchQueued(segIdx)
			}
		}
	}) {
		for _, segIdx := range batch {
			sf.clearPrefetchQueued(segIdx)
		}
		sf.stats.PrefetchMisses.Add(int64(len(batch)))
	}
}

// QueuePrefetchRange queues multiple segments for prefetch.
func (sf *SegmentFetcher) QueuePrefetchRange(startSeg, endSeg int) {
	sf.queueSpeculativeRange(startSeg, endSeg, priorityPrefetch)
}

func (sf *SegmentFetcher) claimPrefetch(segIdx int) (prefetchClaim, bool) {
	sf.inFlightMu.Lock()
	defer sf.inFlightMu.Unlock()
	if _, exists := sf.inFlight[segIdx]; exists {
		return prefetchClaim{}, false
	}
	if sf.cache.GetState(segIdx) == StateFailed {
		sf.cache.ResetFailed(segIdx)
	}
	if !sf.cache.MarkFetching(segIdx) {
		return prefetchClaim{}, false
	}
	promise := &fetchPromise{done: make(chan struct{})}
	sf.inFlight[segIdx] = promise
	return prefetchClaim{segIdx: segIdx, promise: promise}, true
}

func (sf *SegmentFetcher) finishPrefetchClaim(claim prefetchClaim, err error) {
	if err != nil && sf.fillHole(claim.segIdx, err) {
		err = nil
	}
	if err == nil {
		sf.stats.Downloads.Add(1)
	} else {
		sf.stats.DownloadErrors.Add(1)
		if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
			sf.cache.ReleaseFetching(claim.segIdx)
		} else {
			sf.cache.MarkFailed(claim.segIdx, err)
		}
	}
	claim.promise.err = err
	close(claim.promise.done)
	sf.inFlightMu.Lock()
	if sf.inFlight[claim.segIdx] == claim.promise {
		delete(sf.inFlight, claim.segIdx)
	}
	sf.inFlightMu.Unlock()
}

func (sf *SegmentFetcher) fetchPrefetchBatch(ctx context.Context, segIndices []int) error {
	var (
		claims       []prefetchClaim
		writers      []segmentWriter
		messageIDs   []string
		destinations []nntp.BodyDestination
		decoded      [][]byte
		written      []int64
		bodyErrors   []error
		initialized  bool
	)
	err := sf.client.ExecuteWithFailover(ctx, nntp.WorkloadStreamPrefetch, func(conn *nntp.Connection) error {
		if !initialized {
			initialized = true
			for _, segIdx := range segIndices {
				claim, ok := sf.claimPrefetch(segIdx)
				if !ok {
					if sf.cache.GetState(segIdx) == StateOnDisk {
						sf.stats.PrefetchHits.Add(1)
					}
					continue
				}
				claims = append(claims, claim)
				segment := sf.cache.GetSegment(segIdx)
				writer := sf.cache.StreamWriter(segIdx)
				if segment == nil || writer == nil {
					return ErrCacheClosed
				}
				writers = append(writers, writer)
				messageIDs = append(messageIDs, segment.MessageID)
				var destination nntp.BodyDestination
				if sf.cache.memoryMode {
					destination.BufferSource = writer
				} else {
					destination.Writer = writer
				}
				destinations = append(destinations, destination)
			}
		}
		if len(claims) == 0 {
			return nil
		}
		if bodyErrors == nil {
			bodyErrors = make([]error, len(claims))
		}
		cancelFinished := make(chan struct{})
		stopCancel := context.AfterFunc(ctx, func() {
			defer close(cancelFinished)
			_ = conn.Close()
		})
		results, decodeErr := conn.PipelineBodies(messageIDs, destinations)
		if decoded == nil {
			decoded = make([][]byte, len(claims))
			written = make([]int64, len(claims))
		}
		for i, result := range results {
			if len(result.Body) > 0 {
				decoded[i] = result.Body
				bodyErrors[i] = nil
				if result.Error == nil && destinations[i].Writer == nil {
					if n, adoptErr := writers[i].Adopt(result.Body); adoptErr == nil && n > 0 {
						// Failover must not overwrite storage already accepted by this writer.
						written[i] = n
						destinations[i].Skip = true
						decoded[i] = nil
					}
				}
			} else if result.Bytes > 0 {
				written[i] = result.Bytes
				bodyErrors[i] = nil
			} else if result.Error != nil {
				bodyErrors[i] = result.Error
			}
		}
		if !stopCancel() {
			<-cancelFinished
		}
		return decodeErr
	})
	firstErr := err
	for i, claim := range claims {
		if i >= len(writers) || writers[i] == nil {
			claimErr := err
			if claimErr == nil {
				claimErr = ErrCacheClosed
			}
			if firstErr == nil {
				firstErr = claimErr
			}
			sf.finishPrefetchClaim(claim, claimErr)
			continue
		}
		writer := writers[i]
		var writeErr error
		n := int64(0)
		if i < len(written) && written[i] > 0 {
			n = written[i]
		} else if i < len(decoded) && len(decoded[i]) > 0 {
			n, writeErr = writer.Adopt(decoded[i])
		} else {
			if i < len(bodyErrors) {
				writeErr = bodyErrors[i]
			}
			if writeErr == nil {
				writeErr = err
			}
			if writeErr == nil {
				writeErr = &nntp.Error{Type: nntp.ErrorTypeArticleNotFound, Message: "article produced no data after decoding"}
			}
		}
		if writeErr == nil && n == 0 {
			writeErr = &nntp.Error{Type: nntp.ErrorTypeArticleNotFound, Message: "article produced no data after decoding"}
		}
		// A cancelled batch closes its connection; the segment was not
		// fetched, it did not fail.
		if writeErr != nil && ctx.Err() != nil {
			writeErr = ctx.Err()
		}
		if writeErr != nil {
			writer.Discard()
			if firstErr == nil {
				firstErr = writeErr
			}
		} else {
			writer.Finalize()
		}
		sf.finishPrefetchClaim(claim, writeErr)
	}
	return firstErr
}

// prefetchBatch fetches read-ahead segments on one connection. It claims the
// segments only after it holds a connection, so a read that reaches a segment
// still waiting here fetches it as demand. Like doFetchAttempt it has no total
// deadline; a stalled body read fails on its own.
func (sf *SegmentFetcher) prefetchBatch(ctx context.Context, segIndices []int) {
	maxAttempts := sf.config.MaxRetries
	if maxAttempts < 1 {
		maxAttempts = 3
	}
	var err error
retryLoop:
	for attempt := 0; attempt < maxAttempts; attempt++ {
		if attempt > 0 {
			select {
			case <-ctx.Done():
				err = ctx.Err()
				break retryLoop
			case <-time.After(sf.retryBackoff(attempt)):
			}
		}
		if err = sf.fetchPrefetchBatch(ctx, segIndices); err == nil {
			break
		}
		if nntp.IsArticleNotFoundError(err) || nntp.IsYencDecodeError(err) || ctx.Err() != nil {
			break
		}
		if nntp.IsAllProvidersFailed(err) && attempt >= 1 {
			break
		}
	}

	if err != nil && !errors.Is(err, context.Canceled) && !errors.Is(err, context.DeadlineExceeded) {
		sf.logger.Debug().Err(err).
			Int("first_segment", segIndices[0]).
			Int("segments", len(segIndices)).
			Msg("prefetch pipeline failed")
	}
}

// EnsureSegments fetches all missing segments through the shared scheduler.
func (sf *SegmentFetcher) EnsureSegments(ctx context.Context, startSeg, endSeg int) error {
	return sf.PrepareSegments(ctx, startSeg, endSeg)()
}

// PrepareSegments submits all required downloads before returning a waiter.
// Callers can enqueue speculative work after demand owns its queue position.
func (sf *SegmentFetcher) PrepareSegments(ctx context.Context, startSeg, endSeg int) func() error {
	var missing []int
	for i := startSeg; i <= endSeg; i++ {
		switch sf.cache.GetState(i) {
		case StateOnDisk, StateFetching:
			// A fetching segment already has a producer; readFromCache waits
			// on it and re-fetches if that producer gives it up.
		default:
			missing = append(missing, i)
		}
	}
	if len(missing) == 0 {
		return func() error { return nil }
	}

	waits := make([]<-chan error, len(missing))
	for j, segIdx := range missing {
		waits[j] = sf.schedule(ctx, priorityDemand, func() error {
			return sf.fetchWithRetryDirect(sf.ctx, segIdx, nntp.WorkloadStreamDemand)
		})
	}
	return func() error {
		for _, wait := range waits {
			if err := sf.waitScheduled(ctx, wait); err != nil {
				return err
			}
		}
		return nil
	}
}

// StopPrefetch drops the queued read-ahead and aborts the batches in flight.
// It is for a reader that nobody reads any more: on a slow link a batch in
// flight holds its connection for many seconds on data no one will read.
func (sf *SegmentFetcher) StopPrefetch() {
	sf.CancelPendingPrefetch()
	sf.prefetchMu.Lock()
	sf.prefetchCancel()
	sf.prefetchCtx, sf.prefetchCancel = context.WithCancel(sf.ctx)
	sf.prefetchMu.Unlock()
}

// CancelPendingPrefetch drops this reader's queued read-ahead. Tasks already
// running finish and remain reusable; a task taken just before the cancel
// sees the new generation and does nothing.
func (sf *SegmentFetcher) CancelPendingPrefetch() {
	sf.prefetchGen.Add(1)
	var cancelled int64
	for i := range sf.prefetchQueued {
		cancelled += int64(bits.OnesCount64(sf.prefetchQueued[i].Swap(0)))
	}
	if cancelled > 0 {
		sf.stats.PrefetchCancelled.Add(cancelled)
	}
	sf.scheduler.clearQueue(sf.queue)
}

func (sf *SegmentFetcher) pendingPrefetch() int {
	var pending int
	for i := range sf.prefetchQueued {
		pending += bits.OnesCount64(sf.prefetchQueued[i].Load())
	}
	return pending
}

func (sf *SegmentFetcher) fetchWithRetryDirect(ctx context.Context, segIdx int, workload nntp.Workload) error {
	maxAttempts := sf.config.MaxRetries
	if maxAttempts < 1 {
		maxAttempts = 3
	}

	var lastErr error
	for attempt := 0; attempt < maxAttempts; attempt++ {
		if attempt > 0 {
			// Clear the failed state so the segment can be re-fetched, then
			// back off briefly before retrying. ResetFailed is a CAS: if a
			// concurrent reader fetched the segment meanwhile it stays OnDisk.
			sf.cache.ResetFailed(segIdx)
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-sf.ctx.Done():
				return sf.ctx.Err()
			case <-time.After(sf.retryBackoff(attempt)):
			}
		}

		err := sf.fetchDirect(ctx, segIdx, workload)
		if err == nil {
			return nil
		}
		lastErr = err

		// Don't retry permanent errors or cancellations.
		if nntp.IsArticleNotFoundError(err) || nntp.IsYencDecodeError(err) || ctx.Err() != nil || sf.ctx.Err() != nil {
			return err
		}
		// The failover layer already retried per provider and across
		// providers for this error; allow one outer pass for transient
		// blips, then stop rather than multiplying the attempt budget.
		if nntp.IsAllProvidersFailed(err) && attempt >= 1 {
			return err
		}
	}
	return lastErr
}

// retryBackoff returns the delay before the given (1-indexed) retry attempt.
func (sf *SegmentFetcher) retryBackoff(attempt int) time.Duration {
	base := sf.config.RetryDelay
	if base <= 0 {
		base = time.Second
	}
	d := base << (attempt - 1)
	if maxDelay := 5 * time.Second; d > maxDelay {
		d = maxDelay
	}
	return d
}

// Close cancels this reader's work. Shared scheduler workers outlive it.
func (sf *SegmentFetcher) Close() {
	sf.taskMu.Lock()
	if sf.closing {
		sf.taskMu.Unlock()
		return
	}
	sf.closing = true
	sf.taskMu.Unlock()
	sf.cancel()
	sf.scheduler.removeQueue(sf.queue)
	if sf.ownedScheduler {
		sf.scheduler.Close()
	}
	sf.taskWg.Wait()
}

// Error types
var (
	ErrSegmentNotFound = &segmentError{msg: "segment not found"}
	ErrCacheClosed     = &segmentError{msg: "cache closed"}
)

type segmentError struct {
	msg string
}

func (e *segmentError) Error() string {
	return e.msg
}
