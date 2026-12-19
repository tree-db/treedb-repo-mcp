package releasepack

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"
)

const manifestDiscoveryWindow = 30 * time.Second

type discoveredManifest struct {
	release     ghReleasePayload
	raw         []byte
	etag        string
	notModified bool
}

func readDiscoveredManifest(ctx context.Context, client *http.Client, apiBase string, target PackTarget, rel ghReleasePayload, token, etag string) (discoveredManifest, error) {
	url := rel.assetURL(ManifestFileName, token)
	if url == "" {
		return discoveredManifest{}, fmt.Errorf("%w: %s@%s missing %s", ErrPackNotFound, target.Repo, target.Tag, ManifestFileName)
	}
	raw, nextETag, notModified, err := fetchManifestAsset(ctx, client, apiBase, url, token, etag)
	return discoveredManifest{release: rel, raw: raw, etag: nextETag, notModified: notModified}, err
}

func discoverReleaseManifest(ctx context.Context, client *http.Client, apiBase string, target PackTarget, rel ghReleasePayload, token, etag string) (discoveredManifest, error) {
	current, missing := readDiscoveredManifest(ctx, client, apiBase, target, rel, token, etag)
	if !errors.Is(missing, ErrPackNotFound) {
		return current, missing
	}
	// A listed rollback receipt signals a physical commit may be in progress.
	// If an asset URL was present but stale, also retry the discovery.
	eligible := rel.assetURL(ManifestFileName, token) != ""
	for _, a := range rel.Assets {
		if strings.HasPrefix(a.Name, "treedb-index-rollback-") && strings.HasSuffix(a.Name, ".json") {
			eligible = true
			break
		}
	}
	if !eligible {
		return discoveredManifest{}, missing
	}

	// GH release metadata may briefly refer to the deleted asset ID or omit
	// the public manifest during reupload. Rediscover both the manifest and its
	// immutable assets from the same release listing on each pass.
	retryCtx, cancel := context.WithTimeout(ctx, manifestDiscoveryWindow)
	defer cancel()
	for delay := 250 * time.Millisecond; ; delay = min(2*delay, 2*time.Second) {
		select {
		case <-retryCtx.Done():
			if err := ctx.Err(); err != nil {
				return discoveredManifest{}, err
			}
			return discoveredManifest{}, missing
		case <-time.After(delay):
		}

		fresh, err := fetchGitHubRelease(retryCtx, client, apiBase, target, token)
		if err == nil {
			current, err = readDiscoveredManifest(retryCtx, client, apiBase, target, fresh, token, etag)
		}
		if retryCtx.Err() != nil {
			if err := ctx.Err(); err != nil {
				return discoveredManifest{}, err
			}
			return discoveredManifest{}, missing
		}
		if !errors.Is(err, ErrPackNotFound) {
			return current, err
		}
		missing = err
	}
}
