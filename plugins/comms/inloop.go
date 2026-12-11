package main

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"

	"example.com/omni-plugin-comms/internal/inbound"
	"example.com/omni-plugin-comms/internal/scan"
	"example.com/omni/plugin"
)

// attachPayload is one stored file handed to the owner for linking.
type attachPayload struct {
	FileID   string `json:"fileId"`
	Filename string `json:"filename"`
	Kind     string `json:"kind"`
}

// gqlDo adapts the SDK client to the upload package's Do interface.
type gqlDo struct {
	c *plugin.Client
}

func (g gqlDo) Do(ctx context.Context, query string, vars map[string]any, out any) error {
	raw, err := g.c.Execute(ctx, query, vars)
	if err != nil {
		return err
	}
	if out == nil {
		return nil
	}
	if err := json.Unmarshal([]byte(raw), out); err != nil {
		return fmt.Errorf("decode: %w", err)
	}
	return nil
}

// uploader stores scanned bytes and returns the Files row id.
type uploader interface {
	Upload(ctx context.Context, filename, mime string, data []byte) (string, error)
}

// prepareAttachments scans and stores one message's files: blocked and
// encrypted parts become notes without scanning, clean verdicts upload,
// infections note with the signature name. A scanner failure is an error
// (fail closed: the message stays unseen); a single failed upload is a
// note (partial success still files).
func prepareAttachments(ctx context.Context, scanner scan.Scanner, up uploader, msg inbound.Message) ([]attachPayload, []string, error) {
	var notes []string
	for _, s := range msg.Skipped {
		notes = append(notes, fmt.Sprintf("%s skipped: %s", s.Filename, s.Reason))
	}
	var files []scan.File
	var kinds []string
	var mimes []string
	for _, a := range msg.Attachments {
		switch {
		case a.Blocked:
			notes = append(notes, fmt.Sprintf("%s skipped: blocked type", a.Filename))
		case a.Encrypted:
			notes = append(notes, fmt.Sprintf("%s is password-protected, not attached", a.Filename))
		default:
			files = append(files, scan.File{Name: a.Filename, Data: a.Data})
			kinds = append(kinds, a.Kind)
			mime := a.MIME
			if mime == "" {
				mime = "application/octet-stream"
			}
			mimes = append(mimes, mime)
		}
	}
	if len(files) == 0 {
		return nil, notes, nil
	}
	verdicts, err := scanner.Scan(ctx, files)
	if err != nil {
		return nil, notes, fmt.Errorf("scan: %w", err)
	}
	var attached []attachPayload
	for i, v := range verdicts {
		switch {
		case v.Err != nil:
			return attached, notes, fmt.Errorf("scan %s: %w", v.Name, v.Err)
		case v.Infected:
			notes = append(notes, fmt.Sprintf("%s blocked: %s", v.Name, v.Signature))
		case v.Clean:
			id, err := up.Upload(ctx, inbound.HashedName(files[i].Name, files[i].Data), mimes[i], files[i].Data)
			if err != nil {
				notes = append(notes, fmt.Sprintf("%s failed to store: %v", v.Name, err))
				continue
			}
			attached = append(attached, attachPayload{FileID: id, Filename: files[i].Name, Kind: kinds[i]})
		default:
			return attached, notes, fmt.Errorf("scan: no verdict for %s", v.Name)
		}
	}
	return attached, notes, nil
}

func firstNonEmpty(vals ...string) string {
	for _, v := range vals {
		if strings.TrimSpace(v) != "" {
			return strings.TrimSpace(v)
		}
	}
	return ""
}
