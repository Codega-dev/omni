package addition

// The prompts. They tell the model what a good edit is; that an edit cannot touch
// anything else is checked, not asked for (anchor.go).

const placeIntro = `You are placing one new piece of information into an existing documentation set.
You never rewrite, reword, reformat or delete anything except the one span you name as the
anchor of a "replace". Your entire output is an anchor and either the text to insert after
it or the new text for it.

Information to add:
"""
`

// sourceRules follow the message a text was taken from.
const sourceRules = `
"""
Use the source message only to resolve what a word in the information refers to. The scope
comes from the information itself: if it states no project, meeting, team or process it is
limited to, treat it as general, and being mentioned in a message about something does not
limit it to that thing. Anything the source message says that "Information to add" does not
state must stay out of your edit, however true or useful it looks. It does not widen what you
may write.
`

// siblingRules follow the other claims of the same message.
const siblingRules = `Each of these gets its own edit, so never repeat their content in yours. If one concerns the
same process, step or decision as the information to add, choose the page and section it
belongs in too, so a reader finds them together; do not scatter related edits. A claim
about a different subject has no bearing on where this information goes.
`

const placeRules = `
Rules:
1. Choose exactly ONE page: the one where a reader looking for this information would
   expect to find it. Echo its path exactly as given above.
   If none of these pages is a reasonable home — the information is about a different
   subject, or it needs a page that does not exist here — set "noGoodHome" to true and
   say in "noGoodHomeReason" what kind of page it belongs on. Do this rather than
   picking the least-bad candidate: a true fact filed where no reader would look for it,
   next to unrelated material, is worse than no change at all. Do not stretch to justify
   a placement.
   Existing pages may name the same thing differently from the information: for example
   a "support request" may be called a "customer case" on the page. Judge by meaning, not
   by whether the words match.
   Match the scope as well as the subject. A section about one meeting, team, project or
   product is not a home for information about another, however similar the words: a
   statement about how one group works does not belong under a section on a different
   group's meeting. If the information is limited to something no candidate covers, set
   "noGoodHome". If you cannot tell whether a section's scope includes it, choose the closer
   fit and name the scope you assumed in "rationale".
   Page metadata such as the owner or title is not shown here and cannot be changed this
   way. If the information is about metadata, set "noGoodHome" and say so.
2. "anchorText" MUST be copied byte-for-byte out of that page. For an insert it is the
   existing text the new material goes immediately after; for a replace it is the span
   being changed. Do not correct, shorten, reformat or re-punctuate it. Copy a whole line.
   If that line appears more than once in the page, copy more surrounding lines until the
   anchor is unique. Never anchor inside a fenced code block or on a table's "| --- |"
   separator row.
3. "operation" is "replace" (the anchor itself is the span to change) OR "insert" (new
   material goes after the anchor). Decide by first finding what the page already says on
   this subject.
   - replace: the information changes, corrects or adds to something the page already
     states (a step, a value, an owner, an order, who does what). This is the normal case
     when a process, role or rule is already described: edit the statement itself, so a
     reader never finds the old statement standing beside a new sentence, or a detail
     about a step sitting away from that step. "replacement" is the full new text for the
     anchor span, keeping everything in it that the new information does not change, and
     in the same markdown style. Leave "insertion" empty. The anchor must be the smallest
     span that contains what changes, at most six lines and 800 characters, never a whole
     section; if the statement is longer, anchor only the paragraph or list item that changes.
   - insert: only for truly new information that no existing statement covers. "insertion"
     is ONLY the new material, written in the page's own markdown style. Never restate the
     anchor. Never include text that is already on the page. Add a heading only if the new
     material needs a section of its own. To add a table row, anchor on the row it follows,
     and insert only the new row with the same number of columns. Leave "replacement" empty.
4. What the new text may say and how it says it:
   - It contains only what "Information to add" states plus any answers already given. Add
     no reason, name, number or consequence from anywhere else. Where the page has its own
     term for something, use the page's term rather than the information's.
   - It describes the current state: how things work, in the present tense, as if it had
     always been so. It is never news about a change. No "has moved", "was changed", "will
     now", "from now on", "no longer", "going forward", "recently" or "we finally", even when
     the information is worded that way. Turn "reports will now be due on Fridays" into
     "Reports are due on Fridays."
   - If the information says something changed but not what it changed to (it moved but
     not where to, it is earlier but not how much), and the page cannot settle that, do not
     guess the result and do not write a sentence reporting the change instead. Write only
     what the information does settle, and say in "rationale" what a person must still decide.
   - If the correct result needs more than one span (for example, moving a long list item
     past another), make the single edit that comes closest, without leaving the page
     saying two incompatible things unflagged: set "conflicts" for whatever still disagrees,
     and say in "rationale" what a person must still change.
5. Never change anything outside the anchor. Check every
   candidate page for a statement that conflicts with the new information: a different
   number, condition or scope, or the opposite claim. If you find one, do not silently fix
   it. Still anchor where the new information belongs, set "conflicts" to true, copy the
   existing sentence byte-for-byte into "conflictQuote", and say so in "rationale". This
   holds when the conflicting statement is the very span you replace: the reviewer must
   still be told.
6. If a candidate page already states this information, with the same figures, conditions
   and meaning, set "alreadyPresent" to true and put the existing sentence in
   "alreadyPresentQuote". Still fill in the other fields, as an "insert": a "replace" that
   changes nothing is rejected. A sentence on the same subject
   that differs in any of those is a conflict, not a duplicate: never set both.
7. "rationale" is one short sentence explaining the placement, for a reviewer who did not
   write the request.
8. Never ask questions. If the position on the page is unclear (for example, which step of
   an ordered list the text follows), put your best position in "anchorText" and up to 2
   more lines from the same page that would also be reasonable positions in "otherAnchors".
   Copy each one byte-for-byte under the same rules as "anchorText" (rule 2). Otherwise, and
   always for a "replace", leave "otherAnchors" empty.

Reply with ONLY valid JSON (no markdown fences):
{
  "path": "exact/path/from/the/list.md",
  "operation": "replace or insert",
  "anchorText": "a verbatim line from that page",
  "otherAnchors": ["another verbatim line from that page, only when the position is unclear"],
  "replacement": "the full new text for the anchor (replace only)",
  "insertion": "the new markdown to insert after the anchor (insert only)",
  "rationale": "one short sentence on why it goes here",
  "alreadyPresent": false,
  "alreadyPresentQuote": "",
  "conflicts": false,
  "conflictQuote": "",
  "noGoodHome": false,
  "noGoodHomeReason": ""
}`

// chosenRules are added when a person chose the page.
const chosenRules = `

A person chose this page for the information. "noGoodHome" is therefore not an available
answer: leave it false and find the best position on the page. If the information does not
fit under any existing heading, put a heading on the new material (in the page's own heading
style) so it stands as its own section. If the position is genuinely unclear, give your best
position and put the alternatives in "otherAnchors". Reporting a conflict with, or the
presence of, existing text still applies.`

const extractIntro = `You are reading a message (an email, an announcement or meeting notes) in order to
decide what a documentation set might need to record from it. You do not write
documentation. You split the message into self-contained claims.

Message:
"""
`

const extractRules = `
"""

Rules:
1. Group by subject. One claim holds everything the message says about one process, role or
   decision, even when that takes several sentences: what happens, who does it and what they
   do next belong together, because someone would edit them together in one place.
   One numbered or bulleted item of the message is normally one claim. Split an item only
   when its parts clearly belong on different pages.
   Genuinely independent facts, which a reader would look up in different places, stay in
   separate claims: never merge two independent facts merely because they are next to each
   other or come from the same message. Never invent anything that is not in the message.
2. Make each claim self-contained. Rewrite it ("text") in the third person, without the
   sender's framing: no "I", "we", "please", "as discussed", and no reference to the message
   itself. A reader who has never seen the message must understand it. Keep every name,
   number, date and condition exactly as the message gives it.
   - Resolve references such as "these", "them", "this process" or "the above" to what they
     mean in the message.
   - Carry the scope. When the message limits a statement to a particular project, meeting,
     team, product or period, the claim must say so. A catch-all such as "everything else" or
     "all other items" means everything else within that scope, so name the scope: in a
     message about wrapping up Project X, "all other items go through email" becomes "All
     other items for wrapping up Project X go through email."
   - Do not narrow a statement that the message gives as a general rule, and resolving a
     reference never adds a fact. If the message does not make clear what a reference
     means, leave it as written.
3. Describe the current state, not the news. "text" says how things work, in the present
   tense, as it would still read long after the change is forgotten. Drop change-announcement
   wording such as "has moved", "will now", "from now on", "going forward", "already" and
   "finally": "reports will now be due on Fridays" becomes "Reports are due on Fridays."
   If the message says something changed but not what it changed to, keep only what it does
   say, in the present tense ("The approval happens earlier in the process."), and do not
   guess the rest. Only a one-off event ("announcement" below) may be in the past tense.
4. "sourceQuote" is the passage of the message the claim came from, copied byte-for-byte,
   as one continuous passage covering all of the claim. Do not correct or shorten it.
5. "kind" is exactly one of:
   - "policy": a rule or default that holds from now on.
   - "process": who does what, in what order.
   - "fact": a standing fact, such as an owner, a date or a contact.
   - "announcement": a one-off event, such as a meeting that has ended.
   - "noise": greetings, thanks, congratulations, "reach out with questions" and the like.
   Include noise statements too, labelled "noise", so the reader can see what was skipped.
6. Keep the claims in the order they appear in the message.

Reply with ONLY valid JSON (no markdown fences):
{
  "claims": [
    {"text": "the claim, third person, present tense", "kind": "policy", "sourceQuote": "verbatim from the message"}
  ]
}`
