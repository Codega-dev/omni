// Package main implements omni-backup, a GFS backup daemon for the omni stack.
//
// **invariant:** the daemon signals READY=1 only after the startup restore check
// completes; dependent services can rely on a consistent database state by
// ordering themselves After=omni-backup.service.
package main

import (
	"log"
)

var cfg Config

func main() {
	var err error
	cfg, err = loadConfig()
	if err != nil {
		log.Fatalf("config: %v", err)
	}
	if err := runAgent(); err != nil {
		log.Fatalf("agent: %v", err)
	}
}
