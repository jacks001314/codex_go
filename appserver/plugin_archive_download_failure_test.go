package appserver

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"codex_go/plugin"
)

func TestRemotePluginArchiveDownloadAndVerificationFailuresAreDistinct(t *testing.T) {
	var release plugin.RemoteCatalogRelease
	if err := json.Unmarshal([]byte(`{"id":"release-1","bundle_download_error":"unsigned_blocked"}`), &release); err != nil {
		t.Fatal(err)
	}
	cached, err := json.Marshal(release)
	if err != nil || strings.Contains(string(cached), "unsigned_blocked") || strings.Contains(string(cached), "release-1") {
		t.Fatalf("archive diagnostics reached the cached release: %s, %v", cached, err)
	}
	params := &RemotePluginBundleInstallParams{PluginName: "example", BundleDownloadError: release.BundleDownloadError, ReleaseID: release.ReleaseID, Scope: "WORKSPACE"}
	_, err = InstallRemotePluginBundle(context.Background(), nil, params)
	category, _, detail := pluginAnalyticsInstallFailure(err)
	if category != "remote_bundle_missing_download_url" || detail.FailureReason != "unsigned_blocked" || detail.PluginScope != "workspace" || detail.PluginReleaseID != "release-1" {
		t.Fatalf("missing URL classified as %s %+v", category, detail)
	}
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/failure" {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		_, _ = w.Write([]byte("archive"))
	}))
	t.Cleanup(server.Close)
	params.BundleDownloadURL = server.URL + "/failure"
	_, err = InstallRemotePluginBundle(context.Background(), server.Client(), params)
	var download *plugin.RemoteBundleDownloadFailure
	if !errors.As(err, &download) || download.MissingURL || download.Reason != "" {
		t.Fatalf("download error inherited a stale missing-URL reason: %v", err)
	}
	params.BundleDownloadURL = server.URL + "/archive"
	params.Signing = json.RawMessage(`{"bad":"metadata"}`)
	_, err = InstallRemotePluginBundle(context.Background(), server.Client(), params)
	var verification *plugin.PluginArchiveVerificationError
	if !errors.As(err, &verification) || errors.As(err, &download) {
		t.Fatalf("verification failure classified as download error: %v", err)
	}
}
