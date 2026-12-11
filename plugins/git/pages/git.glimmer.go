//go:build ignore

// Package views holds the git plugin's served glimmer files (pages/ — full views).
//
// This is a real glimmer file — the same Build + Wires format garnish
// designs. Garnish opens it directly through the filesystem in development
// (goread.Parse) and parses the served bytes at runtime
// (goread.ParseSource). It is compilable Go configuration: parsed with
// go/ast, never executed. The //go:build ignore tag keeps the headless
// plugin binary from compiling it; only garnish (which links glimmer)
// materializes it.
//
// Round 1 is static: lede, prose, flow, stats, tables and notes are
// authored content matching mockups/git — live state.png. Live figures
// (repository, branch, open drafts, last pull, worktrees rows) arrive in
// a later round once the pushed-row data story is decided.
package views

import (
	"github.com/ricochet2200/glimmer/catalog"
	"github.com/ricochet2200/glimmer/core"
	"github.com/ricochet2200/glimmer/inputs"
	"github.com/ricochet2200/glimmer/layout"
	"github.com/ricochet2200/glimmer/theme"
)

// Git is the git plugin's About panel: what the plugin is, how a change
// flows through it, and what it answers. Static in round 1.
type Git struct{}

// Build lays out this widget's initial child tree. Garnish reads and
// rewrites this method in place — anything else in the file (the struct
// definition, helpers, comments, imports you've added) is preserved.
func (git *Git) Build() {
	git.SetLayout(layout.NewVerticalLayout(theme.Active().Tokens.Space(2)))

	lede := inputs.NewLabel("lede", "A git-backed file plugin. It clones a repository, serves its files, and lets clients edit through draft worktrees that merge back into the default branch.")
	lede.Typography = theme.UITextStyleSubtitle
	git.AddChild(lede)

	prose := inputs.NewLabel("prose", "A conceptual superset of the file protocol — read, write, list, delete, plus worktree management. Clients never touch git: everything goes through the server's reverse-RPC proxy, so a browser build gets the same surface a desktop one does.")
	prose.Typography = theme.UITextStyleBody
	prose.Wrap = true
	git.AddChild(prose)

	flow := inputs.NewContainer("flow")
	flow.SetLayout(layout.NewHorizontalLayout(theme.Active().Tokens.Space(2)))
	flow.SetLayoutCrossAlign(core.AlignCenter)
	cloneBox := inputs.NewCard("flow-clone")
	catalog.ApplyVariant(cloneBox, "Card", "Outlined")
	cloneBox.SetHeadline("Clone on start")
	flow.AddChild(cloneBox)
	arrowA := inputs.NewLabel("flow-arrow-a", "→")
	flow.AddChild(arrowA)
	draftBox := inputs.NewCard("flow-draft")
	catalog.ApplyVariant(draftBox, "Card", "Outlined")
	draftBox.SetHeadline("Open a draft worktree")
	flow.AddChild(draftBox)
	arrowB := inputs.NewLabel("flow-arrow-b", "→")
	flow.AddChild(arrowB)
	editBox := inputs.NewCard("flow-edit")
	catalog.ApplyVariant(editBox, "Card", "Outlined")
	editBox.SetHeadline("Read and write in it")
	flow.AddChild(editBox)
	arrowC := inputs.NewLabel("flow-arrow-c", "→")
	flow.AddChild(arrowC)
	mergeBox := inputs.NewCard("flow-merge")
	catalog.ApplyVariant(mergeBox, "Card", "Outlined")
	mergeBox.SetHeadline("Merge to main")
	flow.AddChild(mergeBox)
	git.AddChild(flow)

	stats := inputs.NewContainer("stats")
	stats.SetLayout(layout.NewHorizontalLayout(theme.Active().Tokens.Space(3)))
	repoTile := inputs.NewContainer("stats-repo")
	repoTile.SetLayout(layout.NewVerticalLayout(theme.Active().Tokens.Space(1)))
	repoCap := inputs.NewLabel("stats-repo-cap", "Repository")
	repoCap.Typography = theme.UITextStyleOverline
	repoTile.AddChild(repoCap)
	repoVal := inputs.NewLabel("stats-repo-val", "git@github.com:ricochet/omni-docs")
	repoVal.Typography = theme.UITextStyleTitle
	repoTile.AddChild(repoVal)
	stats.AddChild(repoTile)
	branchTile := inputs.NewContainer("stats-branch")
	branchTile.SetLayout(layout.NewVerticalLayout(theme.Active().Tokens.Space(1)))
	branchCap := inputs.NewLabel("stats-branch-cap", "Default branch")
	branchCap.Typography = theme.UITextStyleOverline
	branchTile.AddChild(branchCap)
	branchVal := inputs.NewLabel("stats-branch-val", "main")
	branchVal.Typography = theme.UITextStyleTitle
	branchTile.AddChild(branchVal)
	stats.AddChild(branchTile)
	draftsTile := inputs.NewContainer("stats-drafts")
	draftsTile.SetLayout(layout.NewVerticalLayout(theme.Active().Tokens.Space(1)))
	draftsCap := inputs.NewLabel("stats-drafts-cap", "Open drafts")
	draftsCap.Typography = theme.UITextStyleOverline
	draftsTile.AddChild(draftsCap)
	draftsVal := inputs.NewLabel("stats-drafts-val", "3")
	draftsVal.Typography = theme.UITextStyleTitle
	draftsTile.AddChild(draftsVal)
	stats.AddChild(draftsTile)
	pullTile := inputs.NewContainer("stats-pull")
	pullTile.SetLayout(layout.NewVerticalLayout(theme.Active().Tokens.Space(1)))
	pullCap := inputs.NewLabel("stats-pull-cap", "Last pull")
	pullCap.Typography = theme.UITextStyleOverline
	pullTile.AddChild(pullCap)
	pullVal := inputs.NewLabel("stats-pull-val", "3 min")
	pullVal.Typography = theme.UITextStyleTitle
	pullTile.AddChild(pullVal)
	stats.AddChild(pullTile)
	git.AddChild(stats)

	worktreesTitle := inputs.NewLabel("worktrees-title", "Open worktrees")
	worktreesTitle.Typography = theme.UITextStyleTitle
	git.AddChild(worktreesTitle)
	worktreesSub := inputs.NewLabel("worktrees-sub", "each is a branch a client is editing right now")
	worktreesSub.Typography = theme.UITextStyleCaption
	git.AddChild(worktreesSub)
	worktreesHead := inputs.NewContainer("worktrees-head")
	worktreesHead.SetLayout(layout.NewHorizontalLayout(theme.Active().Tokens.Space(3)))
	draftHead := inputs.NewLabel("worktrees-head-draft", "Draft")
	draftHead.Typography = theme.UITextStyleOverline
	draftHead.SetFixedSize(180, 0)
	worktreesHead.AddChild(draftHead)
	branchHead := inputs.NewLabel("worktrees-head-branch", "Branch")
	branchHead.Typography = theme.UITextStyleOverline
	branchHead.SetFixedSize(320, 0)
	worktreesHead.AddChild(branchHead)
	aheadHead := inputs.NewLabel("worktrees-head-ahead", "Ahead")
	aheadHead.Typography = theme.UITextStyleOverline
	aheadHead.Align = inputs.TextAlignRight
	aheadHead.SetFixedSize(80, 0)
	worktreesHead.AddChild(aheadHead)
	filesColHead := inputs.NewLabel("worktrees-head-files", "Files")
	filesColHead.Typography = theme.UITextStyleOverline
	filesColHead.Align = inputs.TextAlignRight
	filesColHead.SetFixedSize(80, 0)
	worktreesHead.AddChild(filesColHead)
	openedHead := inputs.NewLabel("worktrees-head-opened", "Opened")
	openedHead.Typography = theme.UITextStyleOverline
	openedHead.Align = inputs.TextAlignRight
	openedHead.SetFixedSize(140, 0)
	worktreesHead.AddChild(openedHead)
	git.AddChild(worktreesHead)
	worktreeRow0 := inputs.NewContainer("worktrees-row-0")
	worktreeRow0.SetLayout(layout.NewHorizontalLayout(theme.Active().Tokens.Space(3)))
	draft0 := inputs.NewLabel("worktrees-row-0-draft", "kb-rewrite")
	draft0.SetFixedSize(180, 0)
	worktreeRow0.AddChild(draft0)
	branch0 := inputs.NewLabel("worktrees-row-0-branch", "draft/kb-rewrite")
	branch0.SetFixedSize(320, 0)
	worktreeRow0.AddChild(branch0)
	ahead0 := inputs.NewLabel("worktrees-row-0-ahead", "1")
	ahead0.Align = inputs.TextAlignRight
	ahead0.SetFixedSize(80, 0)
	worktreeRow0.AddChild(ahead0)
	files0 := inputs.NewLabel("worktrees-row-0-files", "2")
	files0.Align = inputs.TextAlignRight
	files0.SetFixedSize(80, 0)
	worktreeRow0.AddChild(files0)
	opened0 := inputs.NewLabel("worktrees-row-0-opened", "20 min ago")
	opened0.Align = inputs.TextAlignRight
	opened0.SetFixedSize(140, 0)
	worktreeRow0.AddChild(opened0)
	git.AddChild(worktreeRow0)
	worktreeRow1 := inputs.NewContainer("worktrees-row-1")
	worktreeRow1.SetLayout(layout.NewHorizontalLayout(theme.Active().Tokens.Space(3)))
	draft1 := inputs.NewLabel("worktrees-row-1-draft", "design-refresh")
	draft1.SetFixedSize(180, 0)
	worktreeRow1.AddChild(draft1)
	branch1 := inputs.NewLabel("worktrees-row-1-branch", "draft/design-refresh")
	branch1.SetFixedSize(320, 0)
	worktreeRow1.AddChild(branch1)
	ahead1 := inputs.NewLabel("worktrees-row-1-ahead", "4")
	ahead1.Align = inputs.TextAlignRight
	ahead1.SetFixedSize(80, 0)
	worktreeRow1.AddChild(ahead1)
	files1 := inputs.NewLabel("worktrees-row-1-files", "11")
	files1.Align = inputs.TextAlignRight
	files1.SetFixedSize(80, 0)
	worktreeRow1.AddChild(files1)
	opened1 := inputs.NewLabel("worktrees-row-1-opened", "2 h ago")
	opened1.Align = inputs.TextAlignRight
	opened1.SetFixedSize(140, 0)
	worktreeRow1.AddChild(opened1)
	git.AddChild(worktreeRow1)
	worktreeRow2 := inputs.NewContainer("worktrees-row-2")
	worktreeRow2.SetLayout(layout.NewHorizontalLayout(theme.Active().Tokens.Space(3)))
	draft2 := inputs.NewLabel("worktrees-row-2-draft", "spike-auth")
	draft2.SetFixedSize(180, 0)
	worktreeRow2.AddChild(draft2)
	branch2 := inputs.NewLabel("worktrees-row-2-branch", "draft/spike-auth")
	branch2.SetFixedSize(320, 0)
	worktreeRow2.AddChild(branch2)
	ahead2 := inputs.NewLabel("worktrees-row-2-ahead", "9")
	ahead2.Align = inputs.TextAlignRight
	ahead2.SetFixedSize(80, 0)
	worktreeRow2.AddChild(ahead2)
	files2 := inputs.NewLabel("worktrees-row-2-files", "34")
	files2.Align = inputs.TextAlignRight
	files2.SetFixedSize(80, 0)
	worktreeRow2.AddChild(files2)
	opened2 := inputs.NewLabel("worktrees-row-2-opened", "3 d ago")
	opened2.Align = inputs.TextAlignRight
	opened2.SetFixedSize(140, 0)
	worktreeRow2.AddChild(opened2)
	git.AddChild(worktreeRow2)

	answersTitle := inputs.NewLabel("answers-title", "What it answers")
	answersTitle.Typography = theme.UITextStyleTitle
	git.AddChild(answersTitle)
	answersGroups := inputs.NewContainer("answers-groups")
	answersGroups.SetLayout(layout.NewHorizontalLayout(theme.Active().Tokens.Space(6)))
	filesGroup := inputs.NewContainer("answers-files")
	filesGroup.SetLayout(layout.NewVerticalLayout(theme.Active().Tokens.Space(1)))
	filesHead := inputs.NewLabel("answers-files-head", "Files")
	filesHead.Typography = theme.UITextStyleLabel
	filesGroup.AddChild(filesHead)
	filesRead := inputs.NewLabel("answers-files-read", "git.read")
	filesGroup.AddChild(filesRead)
	filesReaddir := inputs.NewLabel("answers-files-readdir", "git.readdir")
	filesGroup.AddChild(filesReaddir)
	filesWrite := inputs.NewLabel("answers-files-write", "git.write")
	filesGroup.AddChild(filesWrite)
	filesRemove := inputs.NewLabel("answers-files-remove", "git.remove")
	filesGroup.AddChild(filesRemove)
	filesRename := inputs.NewLabel("answers-files-rename", "git.rename")
	filesGroup.AddChild(filesRename)
	answersGroups.AddChild(filesGroup)
	worktreesGroup := inputs.NewContainer("answers-worktrees")
	worktreesGroup.SetLayout(layout.NewVerticalLayout(theme.Active().Tokens.Space(1)))
	worktreesGroupHead := inputs.NewLabel("answers-worktrees-head", "Worktrees")
	worktreesGroupHead.Typography = theme.UITextStyleLabel
	worktreesGroup.AddChild(worktreesGroupHead)
	worktreesList := inputs.NewLabel("answers-worktrees-list", "git.worktrees.list")
	worktreesGroup.AddChild(worktreesList)
	worktreesCreate := inputs.NewLabel("answers-worktrees-create", "git.worktrees.create")
	worktreesGroup.AddChild(worktreesCreate)
	worktreesDelete := inputs.NewLabel("answers-worktrees-delete", "git.worktrees.delete")
	worktreesGroup.AddChild(worktreesDelete)
	worktreesMerge := inputs.NewLabel("answers-worktrees-merge", "git.worktrees.merge")
	worktreesGroup.AddChild(worktreesMerge)
	answersGroups.AddChild(worktreesGroup)
	historyGroup := inputs.NewContainer("answers-history")
	historyGroup.SetLayout(layout.NewVerticalLayout(theme.Active().Tokens.Space(1)))
	historyHead := inputs.NewLabel("answers-history-head", "History")
	historyHead.Typography = theme.UITextStyleLabel
	historyGroup.AddChild(historyHead)
	historyLog := inputs.NewLabel("answers-history-log", "git.log")
	historyGroup.AddChild(historyLog)
	historyShow := inputs.NewLabel("answers-history-show", "git.show")
	historyGroup.AddChild(historyShow)
	answersGroups.AddChild(historyGroup)
	git.AddChild(answersGroups)

	foot := inputs.NewLabel("foot", "The repository is pulled every 5m — change that, the clone directory, or the deploy key under Configure. All five fields need a restart; the clone opens once at startup.")
	foot.Typography = theme.UITextStyleCaption
	foot.Wrap = true
	git.AddChild(foot)
}
