package inbound

import (
	"archive/zip"
	"bytes"
	"crypto/sha256"
	"fmt"
	"io"
	"path"
	"strings"

	"github.com/emersion/go-message/mail"
)

// Attachment caps bound one hostile message: per-part bytes (streamed,
// never buffered past the cap), total bytes, and part count. They sit
// under clamd's 25MB stream default and the 50MB file primitive max.
type Limits struct {
	MaxPartBytes  int64
	MaxTotalBytes int64
	MaxParts      int
}

// DefaultLimits is the v1 envelope: 10MB a part, 25MB and 10 parts a mail.
func DefaultLimits() Limits {
	return Limits{MaxPartBytes: 10 << 20, MaxTotalBytes: 25 << 20, MaxParts: 10}
}

// Attachment is one extracted file part: content plus its safety reading.
// Encrypted marks archives whose contents cannot be verified (zip
// encryption bit via the stdlib reader); Blocked marks executable types
// rejected without scanning. Either converts to a body note downstream.
type Attachment struct {
	Filename  string
	MIME      string
	Data      []byte
	Kind      string
	Encrypted bool
	Blocked   bool
}

// Skipped names a part left out and why: surfaced in the ticket body so
// omission is always visible, never silent.
type Skipped struct {
	Filename string
	Reason   string
}

// blockedExtensions refuse execution without a scan: scripts and
// binaries AV may miss on day zero. Matched case-insensitively on the
// sender's filename.
var blockedExtensions = map[string]bool{
	".exe": true, ".scr": true, ".bat": true, ".cmd": true, ".ps1": true,
	".msi": true, ".jar": true, ".js": true, ".jse": true, ".vbs": true,
	".vbe": true, ".wsf": true, ".wsh": true, ".hta": true, ".lnk": true,
	".dll": true, ".sys": true, ".com": true, ".pif": true, ".gadget": true,
}

// blockedMIMEs refuse the matching transport types outright.
var blockedMIMEs = map[string]bool{
	"application/x-msdownload": true, "application/x-sh": true,
	"application/x-msdos-program": true,
}

// KindForMIME maps a content type onto the TicketAttachments kind
// vocabulary (audio | screenshot | other).
func KindForMIME(mime string) string {
	mime = strings.ToLower(strings.TrimSpace(mime))
	switch {
	case strings.HasPrefix(mime, "audio/"):
		return "audio"
	case strings.HasPrefix(mime, "image/"):
		return "screenshot"
	default:
		return "other"
	}
}

// SanitizeFilename strips paths, control characters, and blank names:
// what lands in storage can never escape its directory or render as
// nothing. An empty result becomes "attachment".
func SanitizeFilename(name string) string {
	name = path.Base(strings.TrimSpace(name))
	var sb strings.Builder
	for _, r := range name {
		if r < 0x20 || r == 0x7f {
			continue
		}
		sb.WriteRune(r)
	}
	if out := strings.TrimSpace(sb.String()); out != "" && out != "." && out != ".." {
		return out
	}
	return "attachment"
}

// HashedName prefixes the content hash: identical bytes resent upload
// once and link twice (the labelfeed dedup pattern).
func HashedName(filename string, data []byte) string {
	sum := sha256.Sum256(data)
	return fmt.Sprintf("att-%x-%s", sum[:8], filename)
}

// zipEncrypted reports whether a zip archive has any encrypted entry,
// via the stdlib reader's flag bit. A corrupt-or-unreadable zip reads
// as uninspectable (true): unverifiable contents earn note-only either
// way. Non-zip input reads false — other containers ride the AV scan.
func zipEncrypted(mime string, data []byte) bool {
	if !strings.HasPrefix(strings.ToLower(mime), "application/zip") &&
		!strings.HasSuffix(strings.ToLower(mime), ".zip") {
		return false
	}
	r, err := zip.NewReader(bytes.NewReader(data), int64(len(data)))
	if err != nil {
		return true
	}
	for _, f := range r.File {
		if f.Flags&0x1 != 0 {
			return true
		}
	}
	return false
}

// collectPart reads one non-body part under the envelope: caps,
// filename, kind, and the safety reading (blocked, encrypted). It
// returns either the file, a skip note, or done=true when the part
// carries no bytes worth keeping. Over-cap and over-count parts become
// notes, never errors (mail must still file).
func collectPart(part *mail.Part, lim Limits, total *int64, count *int) (att *Attachment, skip *Skipped, done bool, err error) {
	mime := strings.ToLower(strings.TrimSpace(part.Header.Get("Content-Type")))
	if i := strings.Index(mime, ";"); i >= 0 {
		mime = strings.TrimSpace(mime[:i])
	}
	name := "attachment"
	if ah, ok := part.Header.(*mail.AttachmentHeader); ok {
		if fn, ferr := ah.Filename(); ferr == nil && strings.TrimSpace(fn) != "" {
			name = SanitizeFilename(fn)
		}
	} else if ih, ok := part.Header.(*mail.InlineHeader); ok {
		// Inline images carry their name in the disposition or
		// content-type params; either is authoritative here.
		if _, params, derr := ih.Header.ContentDisposition(); derr == nil {
			if fn := strings.TrimSpace(params["filename"]); fn != "" {
				name = SanitizeFilename(fn)
			}
		}
	}
	if *count >= lim.MaxParts {
		return nil, &Skipped{Filename: name, Reason: "more than 10 parts"}, false, nil
	}
	remaining := lim.MaxTotalBytes - *total
	if remaining <= 0 {
		return nil, &Skipped{Filename: name, Reason: "mail exceeds 25MB"}, false, nil
	}
	cap := lim.MaxPartBytes
	if remaining < cap {
		cap = remaining
	}
	data, err := io.ReadAll(io.LimitReader(part.Body, cap+1))
	if err != nil {
		return nil, nil, false, fmt.Errorf("inbound: attachment read: %w", err)
	}
	if int64(len(data)) > cap {
		return nil, &Skipped{Filename: name, Reason: "part exceeds 10MB"}, false, nil
	}
	if len(data) == 0 {
		return nil, nil, true, nil
	}
	*total += int64(len(data))
	*count++
	out := &Attachment{Filename: name, MIME: mime, Data: data, Kind: KindForMIME(mime)}
	ext := strings.ToLower(path.Ext(name))
	if blockedExtensions[ext] || blockedMIMEs[mime] {
		out.Blocked = true
	} else if zipEncrypted(mime, data) {
		out.Encrypted = true
	}
	return out, nil, false, nil
}
