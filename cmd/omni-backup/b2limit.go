package main

import (
	"log"
	"strings"
	"sync"
	"time"
)

// b2LimitRetry is how long the agent leaves B2 alone after it was told that
// the account's calls for the day are used up.
const b2LimitRetry = time.Hour

// b2Limit holds back the calls that B2 counts per day (listing and reading,
// with pgBackRest's among them) while the day's are used up. Asking again
// every minute cannot succeed before the cap is raised or the day ends at
// 00:00 UTC. Uploads are not held back: B2 takes them all the same.
//
// **invariant:** every call in the agent's schedule that lists or reads B2
// asks reached first and hands its error to note.
var b2Limit limitGate

type limitGate struct {
	mu    sync.Mutex
	until time.Time
}

// reached reports whether the calls are still held back at now.
func (g *limitGate) reached(now time.Time) bool {
	g.mu.Lock()
	defer g.mu.Unlock()
	return now.Before(g.until)
}

// note holds the calls back for an hour when err says that the day's are used
// up, and reports whether it does.
func (g *limitGate) note(err error, now time.Time) bool {
	if !isB2Limit(err) {
		return false
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	if !now.Before(g.until) {
		log.Printf("b2: the account's calls for today are used up (Caps & Alerts in the B2 account); asking again in %s", b2LimitRetry)
	}
	g.until = now.Add(b2LimitRetry)
	return true
}

// isB2Limit knows the refusal in both of B2's interfaces: the code of its own,
// and the message of the S3 one, which pgBackRest prints.
func isB2Limit(err error) bool {
	if err == nil {
		return false
	}
	s := strings.ToLower(err.Error())
	return strings.Contains(s, "transaction_cap_exceeded") || strings.Contains(s, "transaction cap exceeded")
}
