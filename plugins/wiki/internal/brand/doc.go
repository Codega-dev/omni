// Package brand reads the brand of printed documents from a folder: a
// brand.json file and up to two PNG pictures it names (logo and mark).
//
// The brand belongs to whoever runs the server, never to a page. Nothing here
// is exposed over the GraphQL API; callers load the brand at start and pass it
// to the document renderer.
//
// **invariant:** every fault returns the zero Brand and an error naming the
// key that caused it (or brand.json for a general file fault). A valid brand
// never leaves its folder, and its pictures are PNG of at most 2 MiB and 4000
// pixels a side.
package brand
