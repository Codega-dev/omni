package main

import (
	"net"
	"net/http"
	"strconv"
	"time"

	"example.com/omni/internal/ratelimit"
)

// The email sign-in routes are unauthenticated, so the per-user limiter on
// /query never sees them; this limit keys on the client network instead.
// The auth plugin's per-address budget bounds guessing against one inbox.
// This bounds how fast one client can spray codes and guesses across many
// inboxes, and how many sends it can trigger. Not operator-tunable, for the
// same reason the plugin's budget is not: looser only helps abusers.
const (
	authIPBurst     = 10 // requests admitted back to back
	authIPPerMinute = 10 // sustained requests per minute after the burst
)

// newAuthIPLimiter builds the request-count limiter for the email sign-in
// routes. Units are requests: a full bucket admits authIPBurst, then one
// request every 60/authIPPerMinute seconds.
func newAuthIPLimiter() *ratelimit.Limiter {
	return ratelimit.New(ratelimit.Config{
		Capacity:   authIPBurst,
		RefillRate: authIPPerMinute / 60.0,
		IdleEvict:  10 * time.Minute,
	})
}

// authIPRateLimit admits a request when its client network has budget left
// and answers 429 with Retry-After otherwise. It runs before the body is
// read, so a refused request costs no plugin round trip and sends no email.
func authIPRateLimit(l *ratelimit.Limiter, next http.Handler) http.Handler {
	retryAfter := strconv.Itoa(60 / authIPPerMinute)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !l.Take(clientNetwork(r.RemoteAddr), 1) {
			w.Header().Set("Retry-After", retryAfter)
			http.Error(w, "too many sign-in requests; try again shortly", http.StatusTooManyRequests)
			return
		}
		next.ServeHTTP(w, r)
	})
}

// clientNetwork is the rate-limit key for a connection: the IPv4 address,
// or the /64 for IPv6, since one IPv6 client normally controls a whole /64
// and could otherwise rotate addresses at will. omni terminates TLS itself,
// so RemoteAddr is the real peer. Behind a reverse proxy every client would
// share the proxy's address, and this key would have to come from the
// proxy's forwarded header instead.
func clientNetwork(remoteAddr string) string {
	host, _, err := net.SplitHostPort(remoteAddr)
	if err != nil {
		host = remoteAddr
	}
	ip := net.ParseIP(host)
	if ip == nil {
		return host
	}
	if v4 := ip.To4(); v4 != nil {
		return v4.String()
	}
	return ip.Mask(net.CIDRMask(64, 128)).String() + "/64"
}
