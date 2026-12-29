package main

import (
	"context"
	"encoding/json"
	"sort"

	"example.com/omni-plugin-wiki/internal/validate"
)

// metaField is one front-matter key the wiki acts on, in the JSON a glimmer
// metadata panel reads (glimmer's editors.MetaField). The names and types
// match that contract exactly; this package does not import glimmer.
type metaField struct {
	Key         string            `json:"key"`
	Aliases     []string          `json:"aliases,omitempty"`
	Label       string            `json:"label"`
	Help        string            `json:"help,omitempty"`
	ContextHelp map[string]string `json:"context_help,omitempty"`
	Placeholder string            `json:"placeholder,omitempty"`
	Type        string            `json:"type"`
	Choices     []metaChoice      `json:"choices,omitempty"`
	Required    bool              `json:"required,omitempty"`
	ReadOnly    bool              `json:"read_only,omitempty"`
	YAMLOnly    bool              `json:"yaml_only,omitempty"`
	AppliesTo   []string          `json:"applies_to,omitempty"`
	Group       string            `json:"group,omitempty"`
	DefaultOn   bool              `json:"default_on,omitempty"`
	Invert      bool              `json:"invert,omitempty"`
	Wide        bool              `json:"wide,omitempty"`
	Summary     bool              `json:"summary,omitempty"`
	Standard    string            `json:"standard,omitempty"`
	Export      string            `json:"export,omitempty"`
}

// metaChoice is one option of a choice field.
type metaChoice struct {
	Value string `json:"value"`
	Label string `json:"label,omitempty"`
}

// validateSchema is the schema as the validation engine reads it: the same
// fields, so the rules that run on save and publish are the ones the editor's
// panel shows.
//
// **Ensures:** one entry per field of wikiMetaFields, in order.
func validateSchema() validate.Schema {
	var out validate.Schema
	for _, f := range wikiMetaFields {
		sf := validate.SchemaField{
			Key: f.Key, Aliases: f.Aliases, Label: f.Label, Type: f.Type,
			Required: f.Required, AppliesTo: f.AppliesTo,
		}
		for _, c := range f.Choices {
			sf.Choices = append(sf.Choices, c.Value)
		}
		out.Fields = append(out.Fields, sf)
	}
	return out
}

// Feature groups. A host shows a group's fields only where the feature is in
// use; groupsInUse says which groups apply to this repository.
const (
	groupDocumentControl = "document-control"
	groupManifests       = "manifests"
)

// wikiMetaFields is the schema of keys the wiki acts on: the core keys, then
// the two feature groups. Every other key is not defined anywhere; it passes
// through untouched, byte for byte.
//
// **invariant:** keys and aliases are unique across the list, and every type
// is one glimmer's MetaSchema accepts.
var wikiMetaFields = []metaField{
	{
		Key: "title", Label: "Menu title", Type: "text", Required: true, Wide: true, Summary: true, Standard: "title",
		Help:        "Shown in the sidebar, the browser tab and search results.",
		ContextHelp: map[string]string{"folder": "The folder's name in the sidebar. Also shown in the browser tab and search results."},
	},
	{
		Key: "description", Label: "Summary", Type: "text", Wide: true, Summary: true, Standard: "description",
		Help: "One sentence. Search adds it to every section of the page.",
	},
	{
		Key: "weight", Aliases: []string{"order"}, Label: "Position in menu", Type: "number", Placeholder: "A–Z",
		Help: "Lower first; blank sorts A–Z.",
	},
	{
		Key: "hidden", Aliases: []string{"bookHidden"}, Label: "Hide from menu", Type: "switch",
		Help: "The page still exists at its link.",
	},
	{
		Key: "bookCollapseSection", Label: "Show contents collapsed", Type: "switch", DefaultOn: true, AppliesTo: []string{"folder"},
		Help: "Readers click the folder to see its pages.",
	},
	{
		Key: "owner", Label: "Owner", Type: "person", Placeholder: "Nobody yet", Summary: true, Standard: "authors",
		Help: "Who keeps this page accurate. Shown at the top of the page.",
	},

	{
		Key: "signatures", Aliases: []string{"approvers"}, Label: "Required signers", Type: "tags", Wide: true, Group: groupDocumentControl,
		Help: "Email addresses of the people who must sign this page.",
	},
	{
		Key: "signed", Label: "Signatures", Type: "record", ReadOnly: true, Export: "internal", Group: groupDocumentControl,
		Help: "Written when the page is published. It can't be edited.",
	},
	{
		Key: "hide_signatures", Label: "Show signatures in page and PDF", Type: "switch", Invert: true, Group: groupDocumentControl,
		Help: "Approvals are still required; this only hides the signature block.",
	},
	{
		Key: "version", Label: "Version", Type: "text", Placeholder: "e.g. 1.10", Standard: "version", Group: groupDocumentControl,
		Help: "Shown on the page and on the PDF cover.",
	},

	{
		Key: "partial", Label: "Partial printing", Type: "switch", Group: groupManifests,
		Help: "Lets readers choose which sections to include in the PDF.",
	},
	{
		Key: "always_searchable", Label: "Always searchable", Type: "switch", YAMLOnly: true, Group: groupManifests,
		Help: "In a manifest repository, searches this page even if no manifest lists it.",
	},
}

// groupsInUse lists the feature groups whose keys at least one loaded page
// uses (the key or any alias, spelled exactly), sorted by name, and the
// manifests group once there is a guide file. A repository where no page uses a
// group's keys does not show that group.
//
// **Requires:** s.mu is not held.
// **Ensures:** the result is never nil.
func (s *server) groupsInUse() []string {
	byName := map[string]string{} // key or alias -> group
	for _, f := range wikiMetaFields {
		if f.Group == "" {
			continue
		}
		byName[f.Key] = f.Group
		for _, a := range f.Aliases {
			byName[a] = f.Group
		}
	}
	used := map[string]bool{}
	s.mu.RLock()
	for _, p := range s.pages {
		for _, k := range p.Meta.Keys {
			if g, ok := byName[k]; ok {
				used[g] = true
			}
		}
	}
	if len(s.guides) > 0 {
		used[groupManifests] = true // before a first page can have the keys
	}
	s.mu.RUnlock()
	out := []string{}
	for g := range used {
		out = append(out, g)
	}
	sort.Strings(out)
	return out
}

// metaSchema answers "wiki.meta_schema" with {"fields":[...],
// "groups_in_use":[...]}. The fields are glimmer's MetaSchema; the extra
// top-level key is ignored by its decoder. Groups are judged on the default
// branch's pages, so the answer is the same in every draft.
func (s *server) metaSchema(_ context.Context, _ []byte) ([]byte, error) {
	return json.Marshal(struct {
		Fields      []metaField `json:"fields"`
		GroupsInUse []string    `json:"groups_in_use"`
	}{wikiMetaFields, s.groupsInUse()})
}
