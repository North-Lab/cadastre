package blocklists

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"time"
)

const (
	downloadTimeout = 5 * time.Minute
	maxRedirects    = 10
)

// limits bound the memory and disk that a list can take.
type limits struct {
	fileSize      int64
	domains, line int
}

var maximum = limits{fileSize: 64 << 20, domains: 2_000_000, line: 1 << 20}

func newClient(transport http.RoundTripper) *http.Client {
	return &http.Client{Transport: transport, Timeout: downloadTimeout, CheckRedirect: func(next *http.Request, before []*http.Request) error {
		switch {
		case len(before) >= maxRedirects:
			return fmt.Errorf("it was redirected %d times", maxRedirects)
		case before[len(before)-1].URL.Scheme == "https" && next.URL.Scheme != "https":
			return errors.New("it was redirected from https to " + next.URL.Scheme)
		}
		return nil
	}}
}

// fetch downloads a list if it has changed, and puts it into use if it is good.
func (k *Keeper) fetch(l *list) error {
	k.mu.Lock()
	last := l.copy
	k.mu.Unlock()
	if last != nil && last.URL != l.url {
		last = nil
	}
	response, err := k.request(l, last)
	if err != nil {
		return err
	}
	defer response.Body.Close()
	switch {
	case response.StatusCode == http.StatusNotModified && last != nil:
		return nil
	case response.StatusCode != http.StatusOK:
		return fmt.Errorf("the server answered %s", response.Status)
	}
	file, err := os.CreateTemp(k.dir, "*"+temporarySuffix)
	if err != nil {
		return err
	}
	defer os.Remove(file.Name())
	defer file.Close()
	sum, err := saveBody(file, response.Body, maximum)
	if err != nil {
		return err
	}
	etag, lastModified := response.Header.Get("ETag"), response.Header.Get("Last-Modified")
	if last != nil && last.SHA256 == sum {
		return k.renew(l, last, etag, lastModified)
	}
	return k.install(l, file, last, version{
		URL: l.url, ETag: etag, LastModified: lastModified, SHA256: sum, DownloadedAt: time.Now().UTC().Truncate(time.Second),
	})
}

// request asks for the list only if it is not the last good copy any more.
func (k *Keeper) request(l *list, last *listCopy) (*http.Response, error) {
	request, err := http.NewRequestWithContext(l.ctx, http.MethodGet, l.url, nil)
	if err != nil {
		return nil, err
	}
	request.Header.Set("User-Agent", "Cadastre")
	if last != nil && last.ETag != "" {
		request.Header.Set("If-None-Match", last.ETag)
	}
	if last != nil && last.LastModified != "" {
		request.Header.Set("If-Modified-Since", last.LastModified)
	}
	response, err := k.client.Do(request)
	// The address can have a key in it, which should not get into the log.
	if failed, ok := errors.AsType[*url.Error](err); ok {
		err = failed.Err
	}
	return response, err
}

func saveBody(to io.Writer, body io.Reader, most limits) (sha string, err error) {
	hash := sha256.New()
	size, err := io.Copy(io.MultiWriter(to, hash), io.LimitReader(body, most.fileSize+1))
	if err != nil {
		return "", fmt.Errorf("the download did not finish: %w", err)
	}
	if size > most.fileSize {
		return "", fmt.Errorf("it is larger than %d MiB", most.fileSize>>20)
	}
	return hex.EncodeToString(hash.Sum(nil)), nil
}

func (k *Keeper) install(l *list, file *os.File, last *listCopy, v version) error {
	if _, err := file.Seek(0, io.SeekStart); err != nil {
		return err
	}
	k.installing.Lock()
	defer k.installing.Unlock()
	if l.ctx.Err() != nil {
		return l.ctx.Err()
	}
	domains, skipped, err := parse(file, maximum)
	if err != nil {
		return err
	}
	v.DomainCount, v.SkippedLines = len(domains), skipped
	// So few are more likely a mistake than a real change.
	if last != nil && 2*v.DomainCount < last.DomainCount {
		return fmt.Errorf("it has only %d domains, less than half of the %d in the last good copy", v.DomainCount, last.DomainCount)
	}
	if err := k.replace(l, &listCopy{v, domains}); err != nil {
		return err
	}
	k.mu.Lock()
	defer k.mu.Unlock()
	k.log.Info("a blocklist has a new version", "blocklist", l.name, "domains", v.DomainCount, "skipped_lines", skipped, "sha256", v.SHA256)
	return nil
}

// renew keeps the new validators of a file that is still the same, or every later
// check would download it again.
func (k *Keeper) renew(l *list, last *listCopy, etag, lastModified string) error {
	if last.ETag == etag && last.LastModified == lastModified {
		return nil
	}
	k.installing.Lock()
	defer k.installing.Unlock()
	if l.ctx.Err() != nil {
		return l.ctx.Err()
	}
	renewed := *last
	renewed.ETag, renewed.LastModified = etag, lastModified
	return k.replace(l, &renewed)
}

// replace needs the lock installing.
func (k *Keeper) replace(l *list, c *listCopy) error {
	if err := k.save(l.id, c); err != nil {
		return fmt.Errorf("it could not be stored: %w", err)
	}
	k.mu.Lock()
	defer k.mu.Unlock()
	l.copy = c
	k.publish()
	return nil
}
