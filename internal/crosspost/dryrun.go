package crosspost

import (
	"context"
	"fmt"
	"log/slog"
	"os"
	"sync/atomic"

	"github.com/WhyElEss/go-bsky-mstdn-crossposter/internal/mastodon"
)

// DryRun is a Mastodon that writes nothing: every write is logged as
// "would ..." and gets a made-up id, so threads and quotes run exactly as
// in a real run. Reading the instance limits goes to the real server.
type DryRun struct {
	Real interface {
		Limits(ctx context.Context) (mastodon.Limits, error)
	}
	Log *slog.Logger
	n   atomic.Int64
}

func (d *DryRun) id(prefix string) string { return fmt.Sprintf("%s-%d", prefix, d.n.Add(1)) }

// Limits reads the real instance configuration.
func (d *DryRun) Limits(ctx context.Context) (mastodon.Limits, error) { return d.Real.Limits(ctx) }

// Upload logs the media that would be uploaded.
func (d *DryRun) Upload(ctx context.Context, path, contentType, description string) (string, error) {
	var size int64
	if fi, err := os.Stat(path); err == nil {
		size = fi.Size()
	}
	id := d.id("dry-media")
	d.Log.Info("would upload media", "id", id, "type", contentType, "bytes", size, "alt", description)
	return id, nil
}

// PostStatus logs the status that would be posted.
func (d *DryRun) PostStatus(ctx context.Context, s mastodon.NewStatus, idemKey string) (mastodon.Status, error) {
	id := d.id("dry-status")
	d.Log.Info("would post", "id", id, "reply_to", s.InReplyTo, "visibility", s.Visibility, "language", s.Language,
		"sensitive", s.Sensitive, "media", s.MediaIDs, "text", s.Text)
	return mastodon.Status{ID: id, URL: "https://dry-run.invalid/" + id}, nil
}

// Reblog logs the reblog that would be made.
func (d *DryRun) Reblog(ctx context.Context, id string) (mastodon.Status, error) {
	r := d.id("dry-reblog")
	d.Log.Info("would reblog", "status", id, "id", r)
	return mastodon.Status{ID: r}, nil
}

// Delete logs the deletion that would be made.
func (d *DryRun) Delete(ctx context.Context, id string) error {
	d.Log.Info("would delete", "status", id)
	return nil
}
