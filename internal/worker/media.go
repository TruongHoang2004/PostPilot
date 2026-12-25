package worker

import (
	"context"
	"errors"
	"slices"
	"time"

	"github.com/TruongHoang2004/PostPilot/internal/domain"
)

// A platform with OwnMediaOnly publishes files of the post's workspace only. The worker looks at them again before every
// publication: it is the last place where a file of another workspace, or one its approver has not seen, could slip in.
// A platform that fetches a file itself does so a moment later, so handover.go looks once more.

var (
	errMediaUnread = errors.New("the media files of the post could not be read")
	errNoStorage   = errors.New("object storage is not configured")
)

// ownMedia returns the files of the workspace in ctx behind the URLs, in their order.
func (p *Processor) ownMedia(ctx context.Context, urls []string) ([]domain.MediaAsset, error) {
	found, err := p.store.FindMediaAssets(ctx, urls)
	if err != nil {
		p.logger.Error("Could not look up media files", "error", err)
		return nil, errMediaUnread
	}
	assets := make([]domain.MediaAsset, len(urls))
	for i, url := range urls {
		at := slices.IndexFunc(found, func(a domain.MediaAsset) bool { return a.PublicURL == url })
		if at < 0 {
			return nil, domain.ErrMediaNotFound
		}
		assets[i] = found[at]
	}
	return assets, nil
}

// checkMedia says why the files of the post cannot be published; nil: they can.
func (p *Processor) checkMedia(ctx context.Context, post *domain.Post) error {
	assets, err := p.ownMedia(ctx, post.MediaURLs)
	if err != nil {
		return err
	}
	if p.media == nil {
		return errNoStorage
	}
	for _, asset := range assets {
		info, err := p.media.Stat(ctx, asset.StorageKey)
		switch {
		case errors.Is(err, domain.ErrMediaNotFound):
			return domain.ErrMediaNotFound
		case err != nil:
			p.logger.Error("Could not ask the storage about a media file", "post_id", post.ID, "error", err)
			return errMediaUnread
		case exchanged(post, asset, info.Modified):
			return domain.ErrMediaChanged
		case info.Encoded: // its approver has seen it decoded, the platform would get it as it is stored
			p.logger.Error("A media file is stored with a Content-Encoding", "post_id", post.ID)
			return errMediaUnread
		}
	}
	return nil
}

// exchanged reports whether a file was written again after the approval of the post. A file that is newer than the
// approval as a whole is not meant: only someone who may approve can add one without another review.
func exchanged(post *domain.Post, asset domain.MediaAsset, written time.Time) bool {
	return post.ReviewedAt != nil && !asset.CreatedAt.After(*post.ReviewedAt) && written.After(*post.ReviewedAt)
}

// fileOf finds the file of the run's post that an adapter names by its URL.
func (p *Processor) fileOf(ctx context.Context, r *run, url string) (domain.MediaAsset, error) {
	if !slices.Contains(r.post.MediaURLs, url) {
		return domain.MediaAsset{}, domain.ErrMediaNotFound
	}
	assets, err := p.ownMedia(ctx, []string{url})
	if err != nil {
		return domain.MediaAsset{}, err
	}
	if p.media == nil {
		return domain.MediaAsset{}, errNoStorage
	}
	return assets[0], nil
}

// mediaAddress is PublishRequest.MediaAddress of a run. The run is in the address: otherwise a cache in front of the
// storage could still have what was there before the file was written again. The storage ignores the parameter.
func (p *Processor) mediaAddress(r *run) func(context.Context, string) (string, error) {
	return func(ctx context.Context, url string) (string, error) {
		asset, err := p.fileOf(ctx, r, url)
		if err != nil {
			return "", err
		}
		return p.media.Address(asset.StorageKey) + "?x-start=" + r.id, nil
	}
}

// openMedia is PublishRequest.OpenMedia of a run.
func (p *Processor) openMedia(r *run) func(context.Context, string, int64) (*domain.MediaStream, error) {
	return func(ctx context.Context, url string, offset int64) (*domain.MediaStream, error) {
		asset, err := p.fileOf(ctx, r, url)
		if err != nil {
			return nil, err
		}
		stream, err := p.media.Open(ctx, asset.StorageKey, offset)
		if errors.Is(err, domain.ErrMediaNotFound) {
			return nil, domain.ErrMediaNotFound
		}
		if err != nil {
			p.logger.Error("Could not read a media file", "post_id", r.post.ID, "error", err)
			return nil, errMediaUnread
		}
		if exchanged(r.post, asset, stream.Modified) {
			stream.Body.Close()
			return nil, domain.ErrMediaChanged
		}
		return stream, nil
	}
}

// withoutMedia ends an attempt whose files cannot be published. Nothing was sent to the platform.
func (p *Processor) withoutMedia(r *run, err error) *ending {
	end := &ending{store: domain.RunFailure{RetryCount: r.post.RetryCount, Message: storedReason(err)},
		err: err, alert: alertFailed, stage: stageContent, tried: 1, reason: err}
	if errors.Is(err, errMediaUnread) {
		end.store.RetryCount, end.tried = r.attempt, r.attempt
		p.planRetry(r, end)
	}
	return end
}
