package images

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"syscall"
	"time"
)

// ErrFetch says that an image of another site could not be had. What went wrong is
// in the text and names no address of this network.
var ErrFetch = errors.New("images: the picture could not be fetched")

const (
	fetchTimeout   = 15 * time.Second
	fetchRedirects = 5
)

// Fetcher gets pictures of other sites. The zero value reaches public addresses only.
type Fetcher struct {
	// Allowed reports whether the server may connect to an address; nil is isPublic.
	// Tests, whose sites are on this machine, set it.
	Allowed func(netip.AddrPort) bool
}

// Fetch gets the picture at address and answers its bytes with the extension of what
// they are, whatever the site or the address calls them.
//
// Somebody else chose the address, so the server must not be a way into its own
// network: every connection, those of redirects too, is checked by the numeric
// address it is about to be made to, after the name was looked up. No proxy, no
// cookies and nothing about the person go along.
//
// **On an address that is not http or https, not public, that does not answer 200
// within 15 seconds or after 5 redirects:** ErrFetch.
// **On something CheckUploaded refuses:** its error.
func (f Fetcher) Fetch(ctx context.Context, address string) (data []byte, ext string, err error) {
	if err := webAddress(address); err != nil {
		return nil, "", err
	}
	ctx, cancel := context.WithTimeout(ctx, fetchTimeout)
	defer cancel()
	allowed := f.Allowed
	if allowed == nil {
		allowed = isPublic
	}
	dialer := &net.Dialer{Timeout: fetchTimeout, Control: func(_, at string, _ syscall.RawConn) error {
		if to, err := netip.ParseAddrPort(at); err != nil || !allowed(to) {
			return errNotPublic
		}
		return nil
	}}
	transport := &http.Transport{DialContext: dialer.DialContext, ForceAttemptHTTP2: true, DisableKeepAlives: true}
	client := &http.Client{Transport: transport, CheckRedirect: func(req *http.Request, via []*http.Request) error {
		if len(via) > fetchRedirects {
			return errors.New("it redirects too often")
		}
		return webAddress(req.URL.String())
	}}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, address, nil)
	if err != nil {
		return nil, "", fmt.Errorf("%w: that is no address", ErrFetch)
	}
	req.Header.Set("Accept", "image/png, image/jpeg, image/gif, image/webp, image/bmp")
	req.Header.Set("User-Agent", "omni-wiki")
	resp, err := client.Do(req)
	switch {
	case errors.Is(err, errNotPublic):
		return nil, "", fmt.Errorf("%w: %w", ErrFetch, errNotPublic)
	case errors.Is(err, context.DeadlineExceeded):
		return nil, "", fmt.Errorf("%w: the site did not answer in time", ErrFetch)
	case err != nil:
		return nil, "", fmt.Errorf("%w: the site cannot be reached", ErrFetch)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, "", fmt.Errorf("%w: the site answered %d", ErrFetch, resp.StatusCode)
	}
	data, err = io.ReadAll(io.LimitReader(resp.Body, MaxBytes+1))
	if err != nil {
		return nil, "", fmt.Errorf("%w: the site stopped sending it", ErrFetch)
	}
	if len(data) > MaxBytes {
		return nil, "", fmt.Errorf("%w: it is over %d bytes", ErrTooLarge, MaxBytes)
	}
	ext, _ = KindOf(data)
	if ext == "" {
		return nil, "", ErrUploadType // a sign-in page, most often
	}
	return data, ext, CheckUploaded("picture"+ext, data)
}

// KindOf answers the extension and the media type of a picture that can be uploaded,
// told by its content, or two empty texts.
func KindOf(data []byte) (ext, mediaType string) {
	mediaType = http.DetectContentType(data)
	for _, ext := range []string{".png", ".jpg", ".gif", ".webp", ".bmp"} {
		if uploadTypes[ext] == mediaType {
			return ext, mediaType
		}
	}
	return "", ""
}

var errNotPublic = errors.New("the address is not on the public internet")

func webAddress(address string) error {
	u, err := url.Parse(address)
	if err != nil || u.Host == "" || u.Scheme != "http" && u.Scheme != "https" {
		return fmt.Errorf("%w: only http and https addresses are", ErrFetch)
	}
	return nil
}

// notPublic are the ranges that netip.Addr has no method for: what stands for this
// host, shared and test networks, reserved ones, and those that wrap an IPv4 address.
var notPublic = func() (out []netip.Prefix) {
	for _, p := range []string{
		"0.0.0.0/8", "100.64.0.0/10", "192.0.0.0/24", "192.0.2.0/24", "192.88.99.0/24", "198.18.0.0/15",
		"198.51.100.0/24", "203.0.113.0/24", "240.0.0.0/4",
		"::/96", "64:ff9b::/96", "64:ff9b:1::/48", "100::/64", "2001::/23", "2001:db8::/32", "2002::/16", "fec0::/10",
	} {
		out = append(out, netip.MustParsePrefix(p))
	}
	return out
}()

func isPublic(to netip.AddrPort) bool {
	ip := to.Addr().Unmap().WithZone("")
	if !ip.IsGlobalUnicast() || ip.IsPrivate() { // which leaves loopback, link-local and multicast out
		return false
	}
	for _, p := range notPublic {
		if p.Contains(ip) {
			return false
		}
	}
	return true
}
