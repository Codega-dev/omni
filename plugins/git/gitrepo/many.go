package gitrepo

import (
	"bufio"
	"bytes"
	"errors"
	"fmt"
	"io"
	"log"
	"os"
	"regexp"
	"strconv"
	"strings"
)

const (
	// ReadManyBudget is the most raw file content, in bytes, one ReadMany
	// answers. As base64 in JSON, with the ids, it stays under the 8 MiB the
	// plugin channel carries in one message. A larger blob is never answered
	// by ReadMany.
	ReadManyBudget = 5 << 20
	// ReadManyMaxIDs is the most ids one ReadMany takes, duplicates included.
	ReadManyMaxIDs = 5000
)

// TooLarge names a blob that is bigger than ReadManyBudget, and its size.
type TooLarge struct {
	Version string `json:"version"`
	Size    int64  `json:"size"`
}

// ManyResult is the answer to ReadMany.
type ManyResult struct {
	Files    map[string][]byte `json:"files"`     // bytes by version
	Rest     []string          `json:"rest"`      // ids to ask for again, in request order
	TooLarge []TooLarge        `json:"too_large"` // blobs ReadMany can never answer
}

// blobInfo is one answer of `git cat-file --batch-check`; typ is "missing"
// for an object git does not have.
type blobInfo struct {
	typ  string
	size int64
}

// ReadMany is ReadVersion for many blobs at once: one `git cat-file --batch`
// reads them all. Blobs a partial clone lacks are first fetched from origin in
// one fetch. A repeated id is answered once. Blobs are answered in request
// order until the next would take the content past ReadManyBudget; it and the
// ids after it are Rest, except those over the budget by themselves, which are
// always TooLarge.
//
// **Requires:** at most ReadManyMaxIDs ids, each a 40-character lowercase hex
// blob id.
// **Ensures:** every distinct id is in exactly one of Files, Rest and
// TooLarge, none of which is nil; a non-empty request has a non-empty Files or
// TooLarge, so asking again for Rest ends.
// **On error:** too many ids, a malformed one, an unknown object or a
// non-blob returns an error naming it and no bytes.
func (r *Repo) ReadMany(versions []string) (ManyResult, error) {
	if len(versions) > ReadManyMaxIDs {
		return ManyResult{}, fmt.Errorf("gitrepo: %d versions asked, at most %d in one call", len(versions), ReadManyMaxIDs)
	}
	ids := make([]string, 0, len(versions))
	seen := make(map[string]bool, len(versions))
	for _, v := range versions {
		if !isVersion(v) {
			return ManyResult{}, fmt.Errorf("gitrepo: invalid version %q", v)
		}
		if !seen[v] {
			seen[v] = true
			ids = append(ids, v)
		}
	}
	res := ManyResult{Files: map[string][]byte{}, Rest: []string{}, TooLarge: []TooLarge{}}
	if len(ids) == 0 {
		return res, nil
	}

	r.mu.Lock()
	defer r.mu.Unlock()
	info, err := r.blobSizesLocked(ids)
	if err != nil {
		return ManyResult{}, err
	}
	var take []string
	var total int64
	for _, id := range ids {
		switch size := info[id].size; {
		case size > ReadManyBudget:
			res.TooLarge = append(res.TooLarge, TooLarge{Version: id, Size: size})
		case len(res.Rest) > 0 || total+size > ReadManyBudget:
			res.Rest = append(res.Rest, id)
		default:
			total += size
			take = append(take, id)
		}
	}
	if len(take) == 0 {
		return res, nil
	}
	out, err := runInput(r.mainDir, idLines(take), "cat-file", "--batch")
	if err != nil {
		return ManyResult{}, err
	}
	rd := bufio.NewReader(bytes.NewReader(out))
	for _, id := range take {
		// "<id> blob <size>" LF <bytes> LF
		head, err := rd.ReadString('\n')
		if err != nil || head != fmt.Sprintf("%s blob %d\n", id, info[id].size) {
			return ManyResult{}, fmt.Errorf("gitrepo: cat-file answered %q for %s", head, id)
		}
		b := make([]byte, info[id].size+1)
		if _, err := io.ReadFull(rd, b); err != nil {
			return ManyResult{}, fmt.Errorf("gitrepo: cat-file cut short at %s: %w", id, err)
		}
		res.Files[id] = b[:info[id].size]
	}
	return res, nil
}

// blobSizesLocked returns the size of every id, fetching the ones that are not
// local. The caller holds r.mu; ids are valid and distinct.
//
// **Ensures:** on success every id is a local blob with an entry.
// **On error:** an unknown object or a non-blob is named in the error.
func (r *Repo) blobSizesLocked(ids []string) (map[string]blobInfo, error) {
	// Without lazy fetching, so a partial clone reports what it lacks instead
	// of fetching it one object at a time. A git too old to know the variable
	// fetches here, one by one: slower, same answer.
	info, err := checkBlobs(r.mainDir, ids, false)
	if err != nil {
		return nil, err
	}
	var missing []string
	for _, id := range ids {
		if info[id].typ == "missing" {
			missing = append(missing, id)
		}
	}
	if len(missing) > 0 {
		if err := fetchObjects(r.mainDir, missing); err != nil {
			if m := notOurRef.FindStringSubmatch(err.Error()); m != nil {
				return nil, fmt.Errorf("gitrepo: unknown version %q", m[1])
			}
			if errors.Is(err, errTooLong) {
				return nil, fmt.Errorf("gitrepo: fetch %d blobs: %w", len(missing), err)
			}
			log.Printf("git plugin: fetching %d blobs at once, falling back to one by one: %v", len(missing), err)
		}
		// Lazy fetching on, for whatever the fetch did not bring.
		got, err := checkBlobs(r.mainDir, missing, true)
		if err != nil {
			return nil, err
		}
		for id, in := range got {
			info[id] = in
		}
	}
	for _, id := range ids {
		if info[id].typ != "blob" {
			return nil, fmt.Errorf("gitrepo: unknown version %q", id)
		}
	}
	return info, nil
}

// notOurRef matches upload-pack's refusal of an object origin does not have.
var notOurRef = regexp.MustCompile(`not our ref ([0-9a-f]{40})`)

// fetchObjects fetches the named objects from origin in one fetch, the way
// git itself fetches from a promisor remote. It moves no ref.
//
// **On error:** nothing is promised to have arrived.
func fetchObjects(dir string, ids []string) error {
	return keepNoParts(dir, func() error {
		_, err := runInput(dir, idLines(ids),
			"-c", "fetch.negotiationAlgorithm=noop", "-c", "maintenance.auto=false", "-c", "gc.auto=0",
			"fetch", "origin", "--no-tags", "--no-write-fetch-head", "--recurse-submodules=no", "--stdin")
		return err
	})
}

// checkBlobs runs `git cat-file --batch-check` over ids. With lazy false, an
// object a partial clone lacks is reported "missing". With lazy true git
// fetches it, and the first object it still cannot get ends the call, so an
// unreachable origin is not tried once per id.
//
// **Requires:** every id passed isVersion.
// **Ensures:** on success there is one entry per id.
// **On error:** git failed, or (lazy) an object is unknown.
func checkBlobs(dir string, ids []string, lazy bool) (map[string]blobInfo, error) {
	full := []string{"-C", dir, "cat-file", "--batch-check"}
	cmd := gitCommand(commandLimit, full...)
	cmd.Stdin = strings.NewReader(idLines(ids))
	if !lazy {
		cmd.Env = append(os.Environ(), "GIT_NO_LAZY_FETCH=1")
	}
	var errb bytes.Buffer
	cmd.Stderr = &errb
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return nil, err
	}
	if err := cmd.Start(); err != nil {
		return nil, err
	}
	info := make(map[string]blobInfo, len(ids))
	sc := bufio.NewScanner(stdout)
	for len(info) < len(ids) && sc.Scan() {
		// "<id> <type> <size>" or "<id> missing"
		id := ids[len(info)]
		f := strings.Fields(sc.Text())
		if len(f) < 2 || f[0] != id {
			break
		}
		in := blobInfo{typ: f[1]}
		if len(f) == 3 {
			in.size, _ = strconv.ParseInt(f[2], 10, 64)
		}
		if lazy && in.typ == "missing" {
			break
		}
		info[id] = in
	}
	short := len(info) < len(ids)
	if short {
		_ = cmd.Process.Kill()
	}
	err = cmd.Wait()
	if errors.Is(err, errTooLong) {
		return nil, fmt.Errorf("gitrepo: cat-file: %w", err)
	}
	if short {
		if lazy {
			return nil, fmt.Errorf("gitrepo: unknown version %q", ids[len(info)])
		}
		return nil, errors.Join(fmt.Errorf("gitrepo: cat-file stopped at %s: %s", ids[len(info)], RedactURL(strings.TrimSpace(errb.String()))), err)
	}
	if err != nil {
		return nil, fmt.Errorf("gitrepo: cat-file: %w: %s", err, RedactURL(strings.TrimSpace(errb.String())))
	}
	return info, nil
}

// idLines is ids as the lines a git command reads on stdin.
func idLines(ids []string) string { return strings.Join(ids, "\n") + "\n" }

// runInput is run with stdin, returning stdout as bytes.
//
// **On error:** the error carries git's stderr.
func runInput(dir, stdin string, args ...string) ([]byte, error) {
	cmd := gitCommand(commandLimit, append([]string{"-C", dir}, args...)...)
	cmd.Stdin = strings.NewReader(stdin)
	var out, errb bytes.Buffer
	cmd.Stdout = &out
	cmd.Stderr = &errb
	if err := cmd.Run(); err != nil {
		return nil, fmt.Errorf("git %s: %w: %s",
			strings.Join(redactArgs(args), " "), err, RedactURL(strings.TrimSpace(errb.String())))
	}
	return out.Bytes(), nil
}
