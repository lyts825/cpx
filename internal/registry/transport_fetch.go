package registry

import (
	"context"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

const (
	fetchProgressInterval = 500 * time.Millisecond
	maxFetchRetryDelay    = 5 * time.Second
)

var errDownloadIntegrity = errors.New("ARTIFACT_UNTRUSTED: invalid downloaded object")

type fetchFailure struct {
	err   error
	retry bool
	reset bool
	delay time.Duration
}

// Fetch writes to a new file in the caller's unpublished staging area.
// Publication and reuse of verified objects are owned by the cache caller.
func (t *Transport) Fetch(ctx context.Context, req FetchRequest, destination string) (FetchResult, error) {
	if err := validateFetchRequest(req, destination); err != nil {
		return FetchResult{}, err
	}
	select {
	case t.slots <- struct{}{}:
		defer func() { <-t.slots }()
	case <-ctx.Done():
		return FetchResult{}, ctx.Err()
	}
	var best error
	for _, candidate := range req.URLs {
		result, err := t.fetchCandidate(ctx, req, candidate, destination)
		if err == nil {
			return result, nil
		}
		if ctx.Err() != nil {
			return FetchResult{}, ctx.Err()
		}
		if best == nil || errors.Is(best, ErrDownloadNotFound) || errors.Is(err, errDownloadIntegrity) {
			best = err
		}
	}
	return FetchResult{}, best
}

func validateFetchRequest(req FetchRequest, destination string) error {
	if len(req.URLs) == 0 || req.MaxBytes <= 0 || req.MaxBytes == math.MaxInt64 || destination == "" ||
		(req.SHA256 != "" && !validDigest(req.SHA256)) {
		return fmt.Errorf("DOWNLOAD_CONFIGURATION: invalid download candidates, limit, SHA-256 or destination")
	}
	if req.PartialPath != "" && (req.SHA256 == "" || filepath.Clean(req.PartialPath) == filepath.Clean(destination)) {
		return fmt.Errorf("DOWNLOAD_CONFIGURATION: resumable downloads need a digest and separate partial file")
	}
	if req.IfNoneMatch != "" && (req.SHA256 != "" || len(req.URLs) != 1 || !validFetchETag(req.IfNoneMatch)) {
		return fmt.Errorf("DOWNLOAD_CONFIGURATION: conditional metadata requires one URL and a valid ETag")
	}
	if _, err := os.Lstat(destination); !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("DOWNLOAD_FAILED: staging destination is unavailable")
	}
	return nil
}

func (t *Transport) fetchCandidate(ctx context.Context, req FetchRequest, candidate, destination string) (FetchResult, error) {
	reset := false
	retries := 0
	for {
		if err := ctx.Err(); err != nil {
			return FetchResult{}, err
		}
		part := loadFetchPartial(req.PartialPath, candidate, req.MaxBytes)
		result, failure := t.fetchAttempt(ctx, req, candidate, destination, part)
		if failure.err == nil {
			return result, nil
		}
		if failure.reset && !reset {
			if err := removeFetchPartial(req.PartialPath); err != nil {
				return FetchResult{}, fmt.Errorf("DOWNLOAD_FAILED: cannot remove invalid partial download")
			}
			reset = true
			continue
		}
		if !failure.retry || retries >= t.options.Retries {
			return FetchResult{}, failure.err
		}
		delay := max(failure.delay, min(maxFetchRetryDelay, 100*time.Millisecond<<retries))
		retries++
		timer := time.NewTimer(delay)
		select {
		case <-timer.C:
		case <-ctx.Done():
			timer.Stop()
			return FetchResult{}, ctx.Err()
		}
	}
}

func (t *Transport) fetchAttempt(ctx context.Context, req FetchRequest, candidate, destination string, part fetchPartial) (FetchResult, fetchFailure) {
	resp, err := t.request(ctx, candidate, req.IfNoneMatch, part)
	if err != nil {
		if errors.Is(err, errDownloadPolicy) {
			return FetchResult{}, fetchFailure{err: errDownloadPolicy}
		}
		// net/http errors carry full URLs and can contain proxy credentials.
		return FetchResult{}, fetchFailure{err: fmt.Errorf("DOWNLOAD_FAILED: HTTP request failed"), retry: true}
	}
	defer resp.Body.Close()
	etag := responseFetchETag(resp)
	if resp.StatusCode == http.StatusNotModified {
		validator := resp.Request.Header.Get("If-None-Match")
		if validator != "" && (len(resp.Header.Values("ETag")) == 0 ||
			strings.TrimPrefix(etag, "W/") == strings.TrimPrefix(validator, "W/")) {
			return FetchResult{NotModified: true, ETag: etag}, fetchFailure{}
		}
		return FetchResult{}, fetchFailure{err: fmt.Errorf("%w: unexpected HTTP 304 or ETag", errDownloadIntegrity)}
	}
	failure := checkDownloadStatus(resp)
	if failure.err != nil {
		return FetchResult{}, failure
	}

	size, total, err := fetchResponseRange(resp, etag, part)
	if err != nil {
		return FetchResult{}, fetchFailure{err: err, reset: resp.Request.Header.Get("Range") != ""}
	}
	if total > req.MaxBytes || (total == 0 && !req.AllowEmpty) {
		return FetchResult{}, fetchFailure{err: fmt.Errorf("%w: declared length is outside the download limit", errDownloadIntegrity)}
	}
	if enc := resp.Header.Values("Content-Encoding"); resp.Uncompressed || (len(enc) != 0 &&
		(len(enc) != 1 || !strings.EqualFold(strings.TrimSpace(enc[0]), "identity"))) {
		return FetchResult{}, fetchFailure{err: fmt.Errorf("%w: unsupported Content-Encoding", errDownloadIntegrity)}
	}

	record := fetchPartial{
		Candidate: digestBytes([]byte(candidate)),
		Resource:  fetchResourceDigest(resp.Request.URL),
		ETag:      etag,
		Size:      size,
		Total:     total,
	}
	file, err := openFetchFile(ctx, destination, req.PartialPath, record)
	if err != nil {
		if ctx.Err() != nil {
			return FetchResult{}, fetchFailure{err: ctx.Err()}
		}
		return FetchResult{}, fetchFailure{err: fmt.Errorf("DOWNLOAD_FAILED: cannot open the download staging file"), reset: size > 0}
	}
	defer file.close()
	writeProgress := t.fetchProgress(req, size, total)
	limit := req.MaxBytes
	if total >= 0 {
		limit = total
	}
	body := io.LimitReader(resp.Body, limit-size+1)
	written, copyErr := io.Copy(file.writer(writeProgress), body)
	size += written
	if file.writeErr != nil {
		return FetchResult{}, fetchFailure{err: fmt.Errorf("DOWNLOAD_FAILED: cannot write the download staging file")}
	}
	if size > req.MaxBytes || (total >= 0 && size > total) || (copyErr == nil && size == 0 && !req.AllowEmpty) {
		return FetchResult{}, fetchFailure{err: fmt.Errorf("%w: streamed length is outside the download limit", errDownloadIntegrity)}
	}
	if copyErr != nil || (total >= 0 && size != total) {
		if err := file.keepPartial(); err != nil {
			return FetchResult{}, fetchFailure{err: fmt.Errorf("DOWNLOAD_FAILED: cannot save partial download")}
		}
		return FetchResult{}, fetchFailure{err: fmt.Errorf("DOWNLOAD_FAILED: HTTP response body was interrupted"), retry: true}
	}
	digest := file.digest()
	if req.SHA256 != "" && req.SHA256 != digest {
		return FetchResult{}, fetchFailure{err: fmt.Errorf("%w: SHA-256 mismatch, expected %s, got %s", errDownloadIntegrity, req.SHA256, digest)}
	}
	if err := ctx.Err(); err != nil {
		return FetchResult{}, fetchFailure{err: err}
	}
	if err := file.finish(destination); err != nil {
		return FetchResult{}, fetchFailure{err: fmt.Errorf("DOWNLOAD_FAILED: cannot finish the download staging file")}
	}
	writeProgress(size, true)
	// A redirected metadata response has no validator scoped to the
	// configured URL, so retain its bytes without a reusable validator.
	if resp.Request.Response != nil {
		etag = ""
	}
	return FetchResult{SHA256: digest, Size: size, ETag: etag}, fetchFailure{}
}

func checkDownloadStatus(resp *http.Response) fetchFailure {
	switch status := resp.StatusCode; {
	case status == http.StatusOK || status == http.StatusPartialContent:
		return fetchFailure{}
	case status == http.StatusNotFound || status == http.StatusGone:
		return fetchFailure{err: ErrDownloadNotFound}
	case status == http.StatusRequestedRangeNotSatisfiable && resp.Request.Header.Get("Range") != "":
		return fetchFailure{err: fmt.Errorf("%w: origin rejected the saved byte range", errDownloadIntegrity), reset: true}
	default:
		retry := status == http.StatusRequestTimeout || status == http.StatusTooManyRequests || status >= 500 && status <= 599
		return fetchFailure{
			err:   fmt.Errorf("DOWNLOAD_FAILED: HTTP %d", status),
			retry: retry,
			delay: fetchRetryDelay(resp.Header.Get("Retry-After")),
		}
	}
}

func fetchResponseRange(resp *http.Response, etag string, part fetchPartial) (int64, int64, error) {
	values := resp.Header.Values("Content-Range")
	if resp.StatusCode == http.StatusOK && len(values) == 0 {
		return 0, resp.ContentLength, nil
	}
	if resp.StatusCode == http.StatusPartialContent && len(values) == 1 &&
		resp.Request.Header.Get("Range") != "" && etag == part.ETag {
		span, length, found := strings.Cut(strings.TrimPrefix(values[0], "bytes "), "/")
		start, end, separated := strings.Cut(span, "-")
		from, okFrom := parseRangeNumber(start)
		to, okTo := parseRangeNumber(end)
		total, okTotal := parseRangeNumber(length)
		if strings.HasPrefix(values[0], "bytes ") && found && separated && okFrom && okTo && okTotal &&
			from == part.Size && total == part.Total && to == total-1 &&
			(resp.ContentLength < 0 || resp.ContentLength == total-from) {
			return from, total, nil
		}
	}
	return 0, 0, fmt.Errorf("%w: invalid HTTP byte range", errDownloadIntegrity)
}

func parseRangeNumber(value string) (int64, bool) {
	if value == "" || strings.ContainsFunc(value, func(r rune) bool { return r < '0' || r > '9' }) {
		return 0, false
	}
	n, err := strconv.ParseInt(value, 10, 64)
	return n, err == nil
}

func fetchRetryDelay(header string) time.Duration {
	if seconds, ok := parseRangeNumber(header); ok {
		return time.Duration(min(seconds, int64(maxFetchRetryDelay/time.Second))) * time.Second
	}
	if date, err := http.ParseTime(header); err == nil {
		return min(maxFetchRetryDelay, time.Until(date))
	}
	return 0
}

func readFetchLimit(r io.Reader, maxBytes int64) ([]byte, error) {
	data, err := io.ReadAll(io.LimitReader(r, maxBytes+1))
	if int64(len(data)) > maxBytes {
		return nil, fmt.Errorf("input exceeds size limit")
	}
	return data, err
}

func (t *Transport) fetchProgress(req FetchRequest, downloaded, total int64) func(int64, bool) {
	if t.options.Progress == nil {
		return func(int64, bool) {}
	}
	label := req.Label
	if label == "" {
		label = req.SHA256
	}
	var last time.Time
	report := func(size int64, done bool) {
		if done || time.Since(last) >= fetchProgressInterval {
			t.progress.Lock()
			defer t.progress.Unlock()
			t.options.Progress(FetchProgress{Label: label, Downloaded: size, Total: total, Done: done})
			last = time.Now()
		}
	}
	report(downloaded, false)
	return report
}
