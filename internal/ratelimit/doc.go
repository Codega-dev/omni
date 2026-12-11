// Package ratelimit is the hand-written per-user rate limiter for the
// generated server. It charges each user a budget measured in milliseconds of
// query time: a request is admitted while the user has budget left, the
// budget refills over time, and the request's actual duration is charged back
// afterwards — so genuinely expensive queries throttle a user more than cheap
// ones do. Limiting is in-memory, matching the single-instance deployment
// model. The same buckets also serve fixed-cost limits keyed by anything,
// such as a client network: Take admits and debits atomically, with the
// budget measured in requests rather than milliseconds.
//
// **invariant:** a user has at most one bucket, and a bucket's remaining
// budget never exceeds its capacity.
package ratelimit
