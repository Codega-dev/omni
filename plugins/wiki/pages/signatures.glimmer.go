//go:build ignore

// Package views holds the wiki plugin's served glimmer files (pages/ — full views). See
// drafts.glimmer.go for the format contract: real glimmer file, parsed
// with go/ast, never executed, //go:build ignore keeps it out of the
// headless plugin binary.
package views

import (
	"github.com/ricochet2200/glimmer/inputs"
	"github.com/ricochet2200/glimmer/layout"
	"github.com/ricochet2200/glimmer/theme"
)

// Signatures is the wiki plugin's signatures dialog: heading plus a push-only
// detail scope (the host pushes a wiki.signatures.state answer for a draft, or
// a wiki.signatures.history answer for a page) with who must sign, who has
// signed and when, who is still waited for, the signer's title, and sign /
// withdraw / request.
//
// A signature is a person's legal act: the view only carries the button. The
// host wires it to wiki.sign for the signed-in person, after they have seen
// the pages and signed in again, and nothing signs by itself.
type Signatures struct{}

// Build lays out this widget's initial child tree. Garnish reads and
// rewrites this method in place — anything else in the file (the struct
// definition, helpers, comments, imports you've added) is preserved.
func (signatures *Signatures) Build() {
	signatures.SetLayout(layout.NewVerticalLayout(theme.Active().Tokens.Space(2)))
	wiki_signatures_heading := inputs.NewLabel("wiki-signatures-heading", "Signatures")
	signatures.AddChild(wiki_signatures_heading)
	wiki_signatures_detail := inputs.NewContainer("wiki-signatures-detail")
	wiki_signatures_detail.SetLayout(layout.NewVerticalLayout(theme.Active().Tokens.Space(1)))
	wiki_signatures_status := inputs.NewLabel("wiki-signatures-status", "")
	wiki_signatures_detail.AddChild(wiki_signatures_status)
	wiki_signatures_signers_caption := inputs.NewLabel("wiki-signatures-signers-caption", "Must sign")
	wiki_signatures_detail.AddChild(wiki_signatures_signers_caption)
	wiki_signatures_signers := inputs.NewLabel("wiki-signatures-signers", "")
	wiki_signatures_detail.AddChild(wiki_signatures_signers)
	wiki_signatures_signed_caption := inputs.NewLabel("wiki-signatures-signed-caption", "Signed")
	wiki_signatures_detail.AddChild(wiki_signatures_signed_caption)
	wiki_signatures_signed := inputs.NewLabel("wiki-signatures-signed", "")
	wiki_signatures_detail.AddChild(wiki_signatures_signed)
	wiki_signatures_waiting_caption := inputs.NewLabel("wiki-signatures-waiting-caption", "Waiting for")
	wiki_signatures_detail.AddChild(wiki_signatures_waiting_caption)
	wiki_signatures_waiting := inputs.NewLabel("wiki-signatures-waiting", "")
	wiki_signatures_detail.AddChild(wiki_signatures_waiting)
	wiki_signatures_title_caption := inputs.NewLabel("wiki-signatures-title-caption", "Your title")
	wiki_signatures_detail.AddChild(wiki_signatures_title_caption)
	wiki_signatures_title := inputs.NewTextInput("wiki-signatures-title")
	wiki_signatures_detail.AddChild(wiki_signatures_title)
	wiki_signatures_actions := inputs.NewContainer("wiki-signatures-actions")
	wiki_signatures_actions.SetLayout(layout.NewHorizontalLayout(theme.Active().Tokens.Space(1)))
	wiki_signatures_sign := inputs.NewButton("wiki-signatures-sign", "Sign")
	wiki_signatures_actions.AddChild(wiki_signatures_sign)
	wiki_signatures_withdraw := inputs.NewButton("wiki-signatures-withdraw", "Withdraw")
	wiki_signatures_actions.AddChild(wiki_signatures_withdraw)
	wiki_signatures_request := inputs.NewButton("wiki-signatures-request", "Request signatures")
	wiki_signatures_actions.AddChild(wiki_signatures_request)
	wiki_signatures_detail.AddChild(wiki_signatures_actions)
	signatures.AddChild(wiki_signatures_detail)

	// Wires
	wiki_signatures_sign.SubscribeClicked(func() { signatures.signaturesSign() })
	wiki_signatures_withdraw.SubscribeClicked(func() { signatures.signaturesWithdraw() })
	wiki_signatures_request.SubscribeClicked(func() { signatures.signaturesRequest() })
}

// signaturesSign handles the signatures.sign command. Stub — parsed, never
// executed; the runtime mapping lives in SignaturesBindings below.
func (signatures *Signatures) signaturesSign() {}

// signaturesWithdraw handles the signatures.withdraw command. Stub — parsed,
// never executed; the runtime mapping lives in SignaturesBindings below.
func (signatures *Signatures) signaturesWithdraw() {}

// signaturesRequest handles the signatures.request command. Stub — parsed,
// never executed; the runtime mapping lives in SignaturesBindings below.
func (signatures *Signatures) signaturesRequest() {}

// SignaturesBindings is the data half: push-only record scope plus controller
// command wires, as DraftsBindings in drafts.glimmer.go. Keep SenderIDs in
// sync with the Subscribe calls above.
const SignaturesBindings = `{
  "Records": [
    {
      "Target": "wiki-signatures-detail",
      "Table": "",
      "Fields": [
        {"Target": "wiki-signatures-status", "Column": "status_text"},
        {"Target": "wiki-signatures-signers", "Column": "signers_text"},
        {"Target": "wiki-signatures-signed", "Column": "signed_text"},
        {"Target": "wiki-signatures-waiting", "Column": "waiting_text"},
        {"Target": "wiki-signatures-title", "Column": "last_title"}
      ]
    }
  ],
  "Wires": [
    {"SenderID": "wiki-signatures-sign", "Signal": "Clicked", "Command": "signatures.sign", "Args": []},
    {"SenderID": "wiki-signatures-withdraw", "Signal": "Clicked", "Command": "signatures.withdraw", "Args": []},
    {"SenderID": "wiki-signatures-request", "Signal": "Clicked", "Command": "signatures.request", "Args": []}
  ]
}`
