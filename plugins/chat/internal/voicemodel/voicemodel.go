// Package voicemodel downloads the pinned Parakeet TDT model files and
// verifies them against the manifest before any of them is renamed into
// place.
package voicemodel

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
)

// Version is the pinned model version name.
const Version = "parakeet-tdt-0.6b-v3-int8-1"

// BaseURL is the pinned release base address. It is a variable so tests
// can point it at a local test server; nothing else changes it.
var BaseURL = "https://github.com/Codega-dev/omni-models/releases/download/" + Version

// File is one model file: its name, its exact size in bytes, and its
// SHA-256 (hex).
type File struct {
	Name   string
	Size   int64
	SHA256 string
}

// Manifest is the pinned set of model files: version name, base address
// and the files with their sizes and checksums.
type Manifest struct {
	Version string
	BaseURL string
	Files   []File
}

// PinnedManifest is the pinned model manifest.
var PinnedManifest = Manifest{
	Version: Version,
	BaseURL: BaseURL,
	Files: []File{
		{Name: "encoder.int8.onnx", Size: 653312901, SHA256: "269c3819b33395c9a85b68afa6378d76cb52ccb2f38cb9e657285c23e0a1ebe8"},
		{Name: "decoder.int8.onnx", Size: 11845274, SHA256: "0222a86147299d4dee90edf95b6d13827edb42ad8b7c9cf0b2582f030937c0b5"},
		{Name: "joiner.int8.onnx", Size: 6355277, SHA256: "cbd02f3696e9944970111fb439d9c3fd365a80374565f13f2b9c7007d253fc98"},
		{Name: "tokens.txt", Size: 93939, SHA256: "d58544679ea4bc6ac563d1f545eb7d474bd6cfa467f0a6e2c1dc1c7d37e3c35d"},
	},
}

var (
	errRangeIgnored = errors.New("voicemodel: server does not support range requests")
	errBodyTooLong  = errors.New("voicemodel: response body is longer than the manifest size")
	errBodyShort    = errors.New("voicemodel: response body is shorter than the manifest size")
)

// checksumError reports a file whose bytes do not match the manifest.
type checksumError struct {
	name     string
	expected string
	actual   string
}

func (e *checksumError) Error() string {
	return fmt.Sprintf("voicemodel: %s: checksum mismatch: expected %s, got %s", e.name, e.expected, e.actual)
}

// Option tunes a download. The only non-production option is
// WithTestServer, which permits plain http (a local test server) and
// lets a redirect through to http; the production caller never sets it.
type Option func(*options)

type options struct {
	allowHTTP  bool
	httpClient *http.Client
	baseURL    string
	progress   func(done, total int64)
}

func WithTestServer() Option {
	return func(o *options) { o.allowHTTP = true }
}

// WithProgress reports progress over the whole model: done is the bytes
// in place so far across all files, total the model's size.
func WithProgress(cb func(done, total int64)) Option {
	return func(o *options) { o.progress = cb }
}

// WithHTTPClient overrides the http client (tests only).
func WithHTTPClient(hc *http.Client) Option {
	return func(o *options) {
		if hc != nil {
			o.httpClient = hc
		}
	}
}

type client struct {
	o *options
}

func newClient(opts []Option) *client {
	o := &options{httpClient: &http.Client{}}
	for _, opt := range opts {
		opt(o)
	}
	if o.httpClient == nil {
		o.httpClient = &http.Client{}
	}
	return &client{o: o}
}

// Download makes dir hold the complete, verified model from the pinned
// manifest. Files already in place with the right size and checksum are
// not downloaded again.
func Download(ctx context.Context, dir string, opts ...Option) error {
	return DownloadWith(ctx, dir, PinnedManifest, opts...)
}

// DownloadWith is Download over an explicit manifest, for tests.
func DownloadWith(ctx context.Context, dir string, m Manifest, opts ...Option) error {
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	c := newClient(opts)
	c.o.baseURL = m.BaseURL
	// The caller's callback sees progress over the whole model: bytes
	// done across all files (files already complete count as done) and
	// the model's total size. Each file reports bytes written to it, so
	// add the sizes of the files before it.
	userCB := c.o.progress
	var total int64
	for _, f := range m.Files {
		total += f.Size
	}
	var before int64
	for _, f := range m.Files {
		if userCB != nil {
			base := before
			c.o.progress = func(done, _ int64) { userCB(base+done, total) }
		}
		if err := c.ensureFile(ctx, f, dir); err != nil {
			return err
		}
		before += f.Size
		if userCB != nil {
			userCB(before, total)
		}
	}
	return nil
}

// Complete reports whether dir holds the complete, verified model.
func Complete(dir string) bool {
	for _, f := range PinnedManifest.Files {
		if !fileComplete(filepath.Join(dir, f.Name), f) {
			return false
		}
	}
	return true
}

func (c *client) ensureFile(ctx context.Context, f File, dir string) error {
	dest := filepath.Join(dir, f.Name)
	if fileComplete(dest, f) {
		return nil
	}
	return c.fetchFile(ctx, f, dir)
}

func (c *client) fetchFile(ctx context.Context, f File, dir string) error {
	dest := filepath.Join(dir, f.Name)
	part := dest + ".part"
	for {
		have := partSize(part)
		if have > 0 {
			// A partial file is resumed with a range request; if the
			// server does not support ranges the partial is discarded
			// and the file starts over.
			err := c.resume(ctx, f, part, have)
			if err == nil {
				return nil
			}
			os.Remove(part)
			continue
		}
		if err := c.download(ctx, f, part); err == nil {
			return nil
		} else {
			if ctx.Err() != nil {
				return err
			}
			if partSize(part) > 0 {
				continue
			}
			return err
		}
	}
}

func (c *client) do(ctx context.Context, method, target string, header map[string]string) (*http.Response, error) {
	u, err := url.Parse(target)
	if err != nil {
		return nil, err
	}
	if u.Scheme != "https" && !c.o.allowHTTP {
		return nil, fmt.Errorf("voicemodel: refusing non-https URL %s", target)
	}
	req, err := http.NewRequestWithContext(ctx, method, target, nil)
	if err != nil {
		return nil, err
	}
	for k, v := range header {
		req.Header.Set(k, v)
	}
	hc := c.o.httpClient
	hc.CheckRedirect = func(req *http.Request, via []*http.Request) error {
		u, err := url.Parse(req.URL.String())
		if err != nil {
			return err
		}
		if u.Scheme != "https" && !c.o.allowHTTP {
			return fmt.Errorf("voicemodel: refusing non-https redirect %s", req.URL)
		}
		return nil
	}
	return hc.Do(req)
}

func (c *client) fileURL(f File) string {
	return c.o.baseURL + "/" + f.Name
}

func (c *client) download(ctx context.Context, f File, part string) error {
	target := c.fileURL(f)
	resp, err := c.do(ctx, http.MethodGet, target, nil)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("voicemodel: %s: HTTP %d", f.Name, resp.StatusCode)
	}
	out, err := os.OpenFile(part, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0o644)
	if err != nil {
		return err
	}
	written := int64(0)
	buf := make([]byte, 65536)
	for written < f.Size {
		n, rerr := resp.Body.Read(buf)
		if n > 0 {
			if written+int64(n) > f.Size {
				out.Close()
				os.Remove(part)
				return fmt.Errorf("%w: %s", errBodyTooLong, f.Name)
			}
			if _, werr := out.Write(buf[:n]); werr != nil {
				out.Close()
				return werr
			}
			written += int64(n)
			if c.o.progress != nil {
				c.o.progress(written, f.Size)
			}
		}
		if rerr != nil {
			if rerr == io.EOF {
				break
			}
			out.Close()
			return rerr
		}
	}
	if n, _ := resp.Body.Read(buf); n > 0 {
		out.Close()
		os.Remove(part)
		return fmt.Errorf("%w: %s", errBodyTooLong, f.Name)
	}
	if written < f.Size {
		out.Close()
		return fmt.Errorf("%w: %s", errBodyShort, f.Name)
	}
	out.Close()
	return finishFile(f, part)
}

func (c *client) resume(ctx context.Context, f File, part string, have int64) error {
	target := c.fileURL(f)
	header := map[string]string{"Range": "bytes=" + strconv.FormatInt(have, 10) + "-"}
	resp, err := c.do(ctx, http.MethodGet, target, header)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusOK {
		return errRangeIgnored
	}
	if resp.StatusCode != http.StatusPartialContent {
		return fmt.Errorf("voicemodel: %s: HTTP %d", f.Name, resp.StatusCode)
	}
	return c.copyRange(resp.Body, f, part, have)
}

func (c *client) copyRange(r io.Reader, f File, part string, have int64) error {
	out, err := os.OpenFile(part, os.O_WRONLY|os.O_APPEND, 0o644)
	if err != nil {
		return err
	}
	written := have
	buf := make([]byte, 65536)
	for written < f.Size {
		n, rerr := r.Read(buf)
		if n > 0 {
			if written+int64(n) > f.Size {
				out.Close()
				os.Remove(part)
				return fmt.Errorf("%w: %s", errBodyTooLong, f.Name)
			}
			if _, werr := out.Write(buf[:n]); werr != nil {
				out.Close()
				return werr
			}
			written += int64(n)
			if c.o.progress != nil {
				c.o.progress(written, f.Size)
			}
		}
		if rerr != nil {
			if rerr == io.EOF {
				break
			}
			out.Close()
			return rerr
		}
	}
	if n, _ := r.Read(buf); n > 0 {
		out.Close()
		os.Remove(part)
		return fmt.Errorf("%w: %s", errBodyTooLong, f.Name)
	}
	if written < f.Size {
		out.Close()
		return fmt.Errorf("%w: %s", errBodyShort, f.Name)
	}
	out.Close()
	return finishFile(f, part)
}

func finishFile(f File, part string) error {
	data, err := os.ReadFile(part)
	if err != nil {
		return err
	}
	if int64(len(data)) != f.Size {
		os.Remove(part)
		return fmt.Errorf("%w: %s", errBodyShort, f.Name)
	}
	sum := sha256.Sum256(data)
	actual := hex.EncodeToString(sum[:])
	if actual != f.SHA256 {
		os.Remove(part)
		return &checksumError{name: f.Name, expected: f.SHA256, actual: actual}
	}
	dest := part[:len(part)-len(".part")]
	if err := os.Rename(part, dest); err != nil {
		return err
	}
	return nil
}

func fileComplete(dest string, f File) bool {
	st, err := os.Stat(dest)
	if err != nil || st.Size() != f.Size {
		return false
	}
	h := sha256.New()
	fh, err := os.Open(dest)
	if err != nil {
		return false
	}
	defer fh.Close()
	if _, err := io.Copy(h, fh); err != nil {
		return false
	}
	return hex.EncodeToString(h.Sum(nil)) == f.SHA256
}

func partSize(part string) int64 {
	st, err := os.Stat(part)
	if err != nil {
		return 0
	}
	return st.Size()
}
