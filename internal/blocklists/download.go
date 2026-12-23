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
	maxFileSize     = 64 << 20
	downloadTimeout = 5 * time.Minute
	maxRedirects    = 10
	// smallestPart is the part of the last good copy that a new version must have at
	// least. A smaller one is more likely a mistake than a real change.
	smallestPart = 2
)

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
	if last != nil && last.URL != l.URL {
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
	sum, err := saveBody(file, response.Body)
	if err != nil {
		return err
	}
	if last != nil && last.SHA256 == sum {
		return nil
	}
	return k.install(l, file, last, version{
		URL: l.URL, ETag: response.Header.Get("ETag"), LastModified: response.Header.Get("Last-Modified"), SHA256: sum, DownloadedAt: time.Now().UTC().Truncate(time.Second),
	})
}

// request asks for the list only if it is not the last copy any more.
func (k *Keeper) request(l *list, last *listCopy) (*http.Response, error) {
	request, err := http.NewRequestWithContext(l.ctx, http.MethodGet, l.URL, nil)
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

func saveBody(file *os.File, body io.Reader) (sha string, err error) {
	hash := sha256.New()
	size, err := io.Copy(io.MultiWriter(file, hash), io.LimitReader(body, maxFileSize+1))
	if err != nil {
		return "", fmt.Errorf("the download did not finish: %w", err)
	}
	if size > maxFileSize {
		return "", fmt.Errorf("it is larger than %d MiB", maxFileSize>>20)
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
	domains, skipped, err := parse(file)
	if err != nil {
		return err
	}
	v.Domains, v.SkippedLines = len(domains), skipped
	if last != nil && v.Domains*smallestPart < last.Domains {
		return fmt.Errorf("it has only %d domains, less than half of the %d in the copy in use", v.Domains, last.Domains)
	}
	c := &listCopy{v, domains}
	if err := k.save(l.ID, c); err != nil {
		return fmt.Errorf("it could not be stored: %w", err)
	}
	k.mu.Lock()
	defer k.mu.Unlock()
	l.copy = c
	k.publish()
	k.log.Info("a blocklist has a new version", "blocklist", l.Name, "domains", v.Domains, "skipped_lines", skipped, "sha256", v.SHA256)
	return nil
}
