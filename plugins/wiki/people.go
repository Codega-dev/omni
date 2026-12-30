package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"example.com/omni/plugin"
)

// The people a draft can be assigned to, or a comment can mention.
//
// **invariant:** this is the one handler that tells of people its caller did not
// name. No reader holds it, and it names only people who may read this
// repository's pages themselves: whoever has no part in the wiki is not told of.

const (
	// maxPeople is how many people one answer lists.
	maxPeople = 50
	// peopleBatch is how many accounts are looked up, and asked about, at a time.
	peopleBatch = 100
	// maxPeopleAsked bounds the accounts one request asks omni about.
	maxPeopleAsked = 1000
)

// personOut is a person in wiki.people's answer. Name is their email address
// when their account has no name.
type personOut struct {
	ID    string `json:"id"`
	Name  string `json:"name"`
	Email string `json:"email"`
}

// people is wiki.people.
//
// Request: { query?, rows?, assigned? }. Answer: { people: [{ id, name, email }] },
// by name, or with rows as the page assign_draft.glimmer.go lists them. At most
// maxPeople: those with an active account who may read this repository's
// pages (mayReadHandler, in its group). Of a server with very many accounts it
// looks at the first maxPeopleAsked that match; a longer query finds the others.
//
// **On error:** a malformed request, a server without accounts, or a lookup
// failing. Nobody is listed then.
func (s *server) people(ctx context.Context, body []byte) ([]byte, error) {
	var req struct {
		Query    string `json:"query"`
		Rows     bool   `json:"rows"`
		Assigned string `json:"assigned"`
	}
	if len(bytes.TrimSpace(body)) > 0 {
		if err := json.Unmarshal(body, &req); err != nil {
			return nil, err
		}
	}
	if s.signs.people == nil || s.graph == nil {
		return nil, errors.New("wiki: this server has no accounts to list")
	}
	// Only the plugin may ask what somebody else may do, so it asks as itself.
	ctx = plugin.AsSelf(ctx)
	out := []personOut{}
	for offset := 0; offset < maxPeopleAsked; offset += peopleBatch {
		found, err := s.signs.people.Search(ctx, strings.TrimSpace(req.Query), peopleBatch, offset)
		if err != nil {
			return nil, fmt.Errorf("wiki: list people: %w", err)
		}
		may, err := s.whoMayUse(ctx, found, mayReadHandler)
		if err != nil {
			return nil, fmt.Errorf("wiki: list people: %w", err)
		}
		for i, a := range found {
			if !may[i] {
				continue
			}
			p := personOut{ID: a.ID, Name: a.printedName(), Email: a.Email}
			if p.Name == "" {
				p.Name = p.Email
			}
			if out = append(out, p); len(out) == maxPeople {
				break
			}
		}
		if len(found) < peopleBatch || len(out) == maxPeople {
			break
		}
	}
	if req.Rows {
		return json.Marshal(peopleRows(out, req.Assigned))
	}
	return json.Marshal(struct {
		People []personOut `json:"people"`
	}{out})
}

// whoMayUse reports for each of people whether they may invoke handler in this
// repository, in one question to omni: mayUse for many.
//
// **On error:** omni did not say, and nothing is known of any of them.
func (s *server) whoMayUse(ctx context.Context, people []account, handler string) ([]bool, error) {
	if len(people) == 0 {
		return nil, nil
	}
	in := ""
	if s.group != "" {
		in = fmt.Sprintf(", groupId: %q", s.group)
	}
	var sb strings.Builder
	sb.WriteString("query {\n")
	for i, a := range people {
		fmt.Fprintf(&sb, "  p%d: canPerform(resource: %q, action: \"invoke\", user: %q%s)\n", i, "handler:"+handler, a.ID, in)
	}
	sb.WriteString("}")
	raw, err := s.graph.Execute(ctx, sb.String(), nil)
	if err != nil {
		return nil, err
	}
	var out map[string]bool
	if err := json.Unmarshal(raw, &out); err != nil {
		return nil, err
	}
	may := make([]bool, len(people))
	for i := range people {
		ok, known := out[fmt.Sprintf("p%d", i)]
		if !known {
			return nil, errors.New("the server did not say who may use the wiki")
		}
		may[i] = ok
	}
	return may, nil
}

// peoplePart is what that page shows.
type peoplePart struct {
	Note   string `json:"note"`
	Listed bool   `json:"listed"`
	plugin.Rows
}

// peopleRows has a row for everybody a draft can be given to, which takes an address, with
// assigned as the one selected.
func peopleRows(people []personOut, assigned string) peoplePart {
	out := peoplePart{Rows: plugin.Rows{Rows: []plugin.Row{}}}
	for _, p := range people {
		if p.Email == "" {
			continue
		}
		row := plugin.Row{Key: p.ID, Label: p.Name, Detail: p.Email, Icon: "person", Record: map[string]any{"email": p.Email}}
		if assigned != "" && strings.EqualFold(p.Email, assigned) {
			yes := true
			row.Checked = &yes
		}
		out.Rows.Rows = append(out.Rows.Rows, row)
	}
	out.Total = len(out.Rows.Rows)
	if out.Listed = out.Total > 0; !out.Listed {
		out.Note = "Nobody matches."
	}
	return out
}

// Search looks people up by part of their name or address, however it is spelled.
func (g gqlSigns) Search(ctx context.Context, query string, limit, offset int) ([]account, error) {
	var out struct {
		Users []struct {
			ID    string  `json:"id"`
			Email string  `json:"email"`
			Name  *string `json:"name"`
		} `json:"users"`
	}
	like := "%" + strings.NewReplacer(`\`, `\\`, "%", `\%`, "_", `\_`).Replace(query) + "%"
	if err := g.client.Mutation(ctx, signSearchDoc, map[string]any{"like": like, "limit": limit, "offset": offset}, &out); err != nil {
		return nil, err
	}
	found := make([]account, len(out.Users))
	for i, u := range out.Users {
		found[i] = account{ID: u.ID, Email: u.Email, Kind: "human"}
		if u.Name != nil {
			found[i].Name = *u.Name
		}
	}
	return found, nil
}
