package mediacleanup

import (
	"context"
	"fmt"
	"io"
	"sync"
	"time"

	"github.com/TruongHoang2004/PostPilot/internal/domain"
)

// Backfill exit codes.
const (
	ExitOK       = 0 // every post was cleaned, skipped or (dry-run) inspected
	ExitFailures = 1 // at least one post failed (or the targets could not be listed)
	ExitRefused  = 2 // --apply while MEDIA_CLEANUP_ENABLED is off; nothing was done
)

// Backfill defaults (operator decisions: 5 workers, 1s pause per worker between two posts).
const (
	DefaultBackfillWorkers = 5
	DefaultBackfillPause   = time.Second
)

// RefusedMessage is printed when --apply is refused.
const RefusedMessage = "MEDIA_CLEANUP_ENABLED is off; run without --apply for a dry-run"

// TargetLister lists the posts the backfill processes.
type TargetLister interface {
	ListMediaCleanupTargets(ctx context.Context) ([]domain.MediaCleanupTarget, error)
}

// PostCleaner is what the backfill runs per post (implemented by *Cleaner).
type PostCleaner interface {
	Inspect(ctx context.Context, postID string) (Outcome, error)
	Run(ctx context.Context, postID string, picture PictureSource) (Outcome, error)
}

// BackfillOptions configures one backfill run.
type BackfillOptions struct {
	Apply   bool // false: dry-run (nothing changes)
	Enabled bool // MEDIA_CLEANUP_ENABLED; --apply is refused when false
	Workers int
	Pause   time.Duration
	Out     io.Writer
	// PictureFor returns the platform preview lookup of a post (may be nil).
	PictureFor func(postID string) PictureSource
	// Sleep waits between two posts of one worker (tests replace it).
	Sleep func(ctx context.Context, d time.Duration)
}

// Backfill cleans up the media of every published post that still has some: a queue of post ids read
// by Workers workers, each pausing Pause between two of its posts and making one attempt per post
// (Cleaner.Run, so the job's rules, locks and thumbnails apply). Without Apply it only inspects.
// It prints one line per post and a totals line, and returns the process exit code.
func Backfill(ctx context.Context, lister TargetLister, cleaner PostCleaner, opts BackfillOptions) int {
	if opts.Apply && !opts.Enabled {
		fmt.Fprintln(opts.Out, RefusedMessage)
		return ExitRefused
	}
	if opts.Workers <= 0 {
		opts.Workers = DefaultBackfillWorkers
	}
	if opts.Sleep == nil {
		opts.Sleep = sleepCtx
	}
	targets, err := lister.ListMediaCleanupTargets(ctx)
	if err != nil {
		fmt.Fprintf(opts.Out, "cannot list posts: %v\n", err)
		return ExitFailures
	}
	mode := "dry-run"
	if opts.Apply {
		mode = "apply"
	}
	fmt.Fprintf(opts.Out, "media cleanup backfill (%s): %d published posts with media, %d workers\n", mode, len(targets), opts.Workers)

	queue := make(chan domain.MediaCleanupTarget)
	var (
		mu     sync.Mutex
		totals backfillTotals
		wg     sync.WaitGroup
	)
	for w := 0; w < opts.Workers; w++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			first := true
			for t := range queue {
				if !first {
					opts.Sleep(ctx, opts.Pause)
				}
				first = false
				outcome, err := processTarget(ctx, cleaner, t, opts)
				mu.Lock()
				totals.add(outcome, err)
				fmt.Fprintln(opts.Out, formatLine(t, outcome, err))
				mu.Unlock()
			}
		}()
	}
	for _, t := range targets {
		queue <- t
	}
	close(queue)
	wg.Wait()

	fmt.Fprintln(opts.Out, totals.format(opts.Apply))
	if totals.failed > 0 {
		return ExitFailures
	}
	return ExitOK
}

func processTarget(ctx context.Context, cleaner PostCleaner, t domain.MediaCleanupTarget, opts BackfillOptions) (Outcome, error) {
	tctx := domain.WithTenantContext(ctx, &domain.TenantContext{OrganizationID: t.OrganizationID})
	if !opts.Apply {
		return cleaner.Inspect(tctx, t.PostID)
	}
	var picture PictureSource
	if opts.PictureFor != nil {
		picture = opts.PictureFor(t.PostID)
	}
	return cleaner.Run(tctx, t.PostID, picture)
}

func sleepCtx(ctx context.Context, d time.Duration) {
	if d <= 0 {
		return
	}
	select {
	case <-ctx.Done():
	case <-time.After(d):
	}
}

// formatMB renders a size like pg_size_pretty's MB (1024*1024 bytes).
func formatMB(bytes int64) string {
	return fmt.Sprintf("%.1f MB", float64(bytes)/(1024*1024))
}

func formatLine(t domain.MediaCleanupTarget, o Outcome, err error) string {
	result := string(o.Result)
	if err != nil {
		result = "failed: " + err.Error()
	}
	return fmt.Sprintf("post=%s workspace=%q (%s) files=%d size=%s result=%s",
		t.PostID, t.OrganizationName, t.OrganizationID, o.Files, formatMB(o.Bytes), result)
}

type backfillTotals struct {
	posts, files    int // deleted (apply) or would delete (dry-run)
	bytes           int64
	skipped, failed int
}

func (t *backfillTotals) add(o Outcome, err error) {
	switch {
	case err != nil:
		t.failed++
	case o.Result == ResultDeleted || o.Result == ResultWouldDelete:
		t.posts++
		t.files += o.Files
		t.bytes += o.Bytes
	default:
		t.skipped++
	}
}

func (t backfillTotals) format(apply bool) string {
	verb := "would delete"
	if apply {
		verb = "deleted"
	}
	return fmt.Sprintf("total: %s posts=%d files=%d size=%s; skipped=%d failed=%d",
		verb, t.posts, t.files, formatMB(t.bytes), t.skipped, t.failed)
}
