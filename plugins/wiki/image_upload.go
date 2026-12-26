package main

import (
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"path"
	"strings"
	"sync"
	"time"

	"example.com/omni-plugin-wiki/internal/images"
	"example.com/omni/plugin"
)

// Page images without a grant on Files. The plugin moves nothing itself: it
// makes the Files rows with its own key, and hands people short links to the
// bytes. Such a link works for whoever holds it until it expires, so both are
// short, answered only to the caller, and never logged.

const (
	// imageLinkTTL is how long the links of wiki.image.read and
	// wiki.image.upload work.
	imageLinkTTL = 5 * time.Minute
	// uploadTicketTTL is how long after it was asked for an upload can be saved.
	uploadTicketTTL = time.Hour
)

// errUploadTicket refuses an upload that is not the caller's to save. It does
// not say which of its reasons holds; the way on is the same for all.
var errUploadTicket error = &plugin.CodedError{Code: plugin.CodeNotAllowed,
	Message: "wiki: that upload is not yours, or too old to save; upload the image again"}

// uploadTicket is what the `upload` text of wiki.image.upload says: this person
// may save this file, until then.
type uploadTicket struct {
	File    string `json:"f"`
	User    string `json:"u"`
	Expires int64  `json:"x"`
}

// uploadSeal seals upload tickets with a key that never leaves the process and
// ends with it. The plugin is the only one of its kind on a server
// (ModeExclusive), and after a restart an image on its way is uploaded again.
//
// **invariant:** wiki.image.save reads a file with the plugin's own grants only
// for a ticket sealed here for the caller. The plugin's grants reach every file
// of every group, so nothing a client can write by itself (a file id, a name, a
// folder) may stand in for the ticket.
type uploadSeal struct {
	once sync.Once
	key  [32]byte
}

func (s *uploadSeal) mac(payload string) string {
	s.once.Do(func() {
		if _, err := rand.Read(s.key[:]); err != nil {
			panic(err) // no randomness: nothing sealed would mean anything
		}
	})
	h := hmac.New(sha256.New, s.key[:])
	h.Write([]byte("wiki.image.upload\n" + payload))
	return base64.RawURLEncoding.EncodeToString(h.Sum(nil))
}

func (s *uploadSeal) seal(t uploadTicket) string {
	raw, _ := json.Marshal(t)
	payload := base64.RawURLEncoding.EncodeToString(raw)
	return payload + "." + s.mac(payload)
}

// open answers the file a ticket is for.
//
// **On a ticket not sealed here, sealed for somebody else or past its time:**
// errUploadTicket.
func (s *uploadSeal) open(ticket, userID string, now time.Time) (string, error) {
	payload, sum, ok := strings.Cut(ticket, ".")
	if !ok || !hmac.Equal([]byte(sum), []byte(s.mac(payload))) {
		return "", errUploadTicket
	}
	var t uploadTicket
	raw, err := base64.RawURLEncoding.DecodeString(payload)
	if err != nil || json.Unmarshal(raw, &t) != nil {
		return "", errUploadTicket
	}
	if userID == "" || t.User != userID || now.Unix() >= t.Expires {
		return "", errUploadTicket
	}
	return t.File, nil
}

// uploadHeader is one header a client must send with the bytes, in the shape of
// omni's own requestUpload answer.
type uploadHeader struct {
	Name  string `json:"name"`
	Value string `json:"value"`
}

// imageUpload is wiki.image.upload: a link to upload one image to, for
// wiki.image.save to commit.
//
// Request: { name, type, size }: the file's name, its media type and its exact
// size in bytes. Answer: { upload, url, method, headers: [{name, value}],
// expires_at }. The client sends the bytes to url with method and headers, then
// calls wiki.image.save with upload.
//
// The Files row is the plugin's own, in the .wiki-images/uploads folder of the
// group callerReadGroup chooses. So the caller needs no grant on Files and gets
// none: the link writes one new object and reads nothing, and the row is out of
// reach of a caller who could not read Files before. The sweep deletes the row
// and its bytes after stagingLife, saved, abandoned or never sent.
//
// What is declared here only sets the link's limits. wiki.image.save looks at
// the bytes.
//
// **Requires:** the git backend; an identity with a user id and a group; a name,
// type and size images.CheckDeclared accepts, which leaves SVG out.
// **On a file it does not accept:** NOT_ALLOWED, and nothing is made.
func (s *server) imageUpload(ctx context.Context, body []byte) ([]byte, error) {
	var req struct {
		Name string `json:"name"`
		Type string `json:"type"`
		Size int64  `json:"size"`
	}
	if err := json.Unmarshal(body, &req); err != nil {
		return nil, err
	}
	if _, err := s.blobs(); err != nil {
		return nil, err
	}
	if s.files == nil {
		return nil, errors.New("wiki: images require file storage")
	}
	id, _ := plugin.IdentityFromContext(ctx)
	if id.UserID == "" {
		return nil, plugin.Refusef(plugin.CodeNotAllowed, "wiki: only somebody with an account can upload an image")
	}
	if err := images.CheckDeclared(req.Name, req.Type, req.Size); err != nil {
		return nil, plugin.Refusef(plugin.CodeNotAllowed, "wiki: image %q: %v", req.Name, err)
	}
	group, err := callerReadGroup(ctx)
	if err != nil {
		return nil, err
	}
	asked := time.Now()
	up, err := s.files.stage(ctx, group, "upload"+strings.ToLower(path.Ext(req.Name)), req.Type, req.Size, imageLinkTTL)
	if err != nil {
		return nil, err
	}
	return json.Marshal(struct {
		Upload    string         `json:"upload"`
		URL       string         `json:"url"`
		Method    string         `json:"method"`
		Headers   []uploadHeader `json:"headers"`
		ExpiresAt string         `json:"expires_at"`
	}{
		s.uploads.seal(uploadTicket{File: up.ID, User: id.UserID, Expires: asked.Add(uploadTicketTTL).Unix()}),
		up.URL, up.Method, append([]uploadHeader{}, up.Headers...), asked.Add(imageLinkTTL).UTC().Format(time.RFC3339),
	})
}

// upload is the image a save commits: the Files id and the bytes it had when
// they were checked.
type uploadedImage struct {
	fileID string
	data   []byte
}

// ticketImage reads the image an upload ticket of the caller's stands for, and
// confirms its row, which the caller has no grant to do.
//
// **Ensures:** the bytes are an image CheckUploaded accepts under name.
func (s *server) ticketImage(ctx context.Context, ticket, name string) (uploadedImage, error) {
	id, _ := plugin.IdentityFromContext(ctx)
	fileID, err := s.uploads.open(ticket, id.UserID, time.Now())
	if err != nil {
		return uploadedImage{}, err
	}
	if err := s.files.confirm(ctx, fileID); err != nil {
		// The reason can name the storage behind omni, which is not the caller's
		// business.
		log.Printf("wiki: upload %s cannot be confirmed: %v", fileID, err)
		return uploadedImage{}, plugin.Refusef(plugin.CodeNotAllowed, "the upload has not arrived, or is not the size it was said to be")
	}
	meta, err := s.files.meta(ctx, fileID)
	if err != nil {
		return uploadedImage{}, err
	}
	data, err := s.fetchImage(ctx, fileID, meta)
	if err != nil {
		return uploadedImage{}, err
	}
	return uploadedImage{fileID, data}, images.CheckUploaded(name, data)
}

// ownImage reads the image of a Files id the client names: a file the caller
// could read without the wiki. omni decides that, asked as the caller, because
// the plugin's own key reads every file there is.
func (s *server) ownImage(ctx context.Context, fileID, name string) (uploadedImage, error) {
	asCaller, err := plugin.AsCaller(ctx)
	if err != nil {
		return uploadedImage{}, plugin.Refusef(plugin.CodeNotAllowed, "only a person's own file can be saved")
	}
	meta, err := s.files.meta(asCaller, fileID)
	if err != nil {
		return uploadedImage{}, err
	}
	if !meta.confirmed {
		return uploadedImage{}, errors.New("upload is not confirmed")
	}
	if !callerOwnsGroup(ctx, meta.groupID) {
		return uploadedImage{}, errors.New("that upload is not yours to use")
	}
	data, err := s.fetchImage(ctx, fileID, meta)
	if err != nil {
		return uploadedImage{}, err
	}
	return uploadedImage{fileID, data}, images.Check(name, data)
}

// fetchImage reads a file's bytes, none of them when the row already says they
// are too many.
func (s *server) fetchImage(ctx context.Context, fileID string, meta fileMeta) ([]byte, error) {
	if meta.size > images.MaxBytes {
		return nil, fmt.Errorf("%w: it is %d bytes", images.ErrTooLarge, meta.size)
	}
	return s.files.fetch(ctx, fileID, meta.size)
}
