// Package review holds the rules for changing a page's saved review state, its
// comment threads and pending suggested edits, as pure functions: what a
// request may hold (Decode), who may change what, and which times and authors
// the server decides (Change.Apply). The form itself, and how two copies fold
// into one, are glimmer's editors.Review and editors.MergeReview.
//
// **invariant:** nothing here reads a clock, a file or the network; the caller
// passes the time and a lookup of user ids. No argument is modified.
//
// **invariant:** a time, or a comment's author, in the result was put there by
// Apply or was already stored. What a request says of them is not used.
//
// **invariant:** an id in a stored Removed never comes back, and an item that a
// request leaves out is kept.
//
// **invariant:** Apply does all that a request asks or refuses all of it. What a
// request merely repeats from an older copy asks for nothing.
package review
