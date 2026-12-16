package main

import (
	"context"
	"fmt"
	"strings"
)

// Swap for small machines. A 2 GB DigitalOcean droplet ships with no swap, and
// the omni stack's memory limits (packaging/omni.slice) assume the kernel can
// push cold pages out instead of killing something. deploy step 9 creates a
// swap file when, and only when, the box has no active swap at all.
const (
	swapFile   = "/swapfile"
	swapStage  = "/swapfile.omni-new" // built here, renamed to swapFile once it is complete swap
	swapSizeMB = 2048
	swapFstab  = swapFile + " none swap sw 0 0"
)

// ensureSwap makes sure the box has swap and returns the line deploy prints.
//
//   - Any active swap (zram, a partition, a file) means skip: the operator or
//     the image already decided. The one exception is our own /swapfile
//     being active without its fstab line (a run interrupted after swapon):
//     the line is added, nothing else changes.
//   - Otherwise the file is built under swapStage and renamed to /swapfile
//     only once mkswap has succeeded, so /swapfile never exists half made. A
//     rerun after an interruption therefore sees one of: no file (start
//     over, removing any stale swapStage), or a complete swap file (restorecon,
//     swapon, fstab). A /swapfile that is not valid swap makes swapon fail
//     with a clear error; deploy never deletes a file it did not just build.
//   - The file is allocated with dd, not fallocate: a swap file must have no
//     holes, which XFS (the EL10 root file system) does not guarantee for
//     fallocate. It is created empty with mode 0600 by writeFile and then
//     filled in place, so it is never readable by anyone else.
//   - SELinux: when SELinux is on (the enforce file exists), the renamed file
//     is relabelled by restorecon. The policy labels /swapfile
//     etc_runtime_t, not swapfile_t; that is fine because swapon runs in a
//     domain that is files_unconfined_type (unconfined_t for an operator,
//     cloud_init_t from cloud-init, fsadm_t when systemd runs swapon for the
//     fstab swap unit at boot), and the targeted policy allows exactly those
//     the swapon permission on every file_type (checked against
//     selinux-policy-targeted 42.1.21 with setools). init_t itself needs
//     nothing: it only reads /etc/fstab.
func ensureSwap(ctx context.Context, d deployDeps) (string, error) {
	raw, err := d.readFile(d.paths.swaps)
	if err != nil {
		return "", fmt.Errorf("read %s: %w", d.paths.swaps, err)
	}
	active := activeSwaps(string(raw))
	if len(active) > 0 {
		for _, name := range active {
			if name == swapFile {
				if err := ensureSwapFstab(d); err != nil {
					return "", err
				}
				return "swap is active (" + swapFile + "); fstab keeps it across reboots", nil
			}
		}
		return "the box already has swap; left alone", nil
	}

	if !d.exists(swapFile) {
		// A stale stage file is ours, from an interrupted run.
		if err := d.run(ctx, "rm", "-f", swapStage); err != nil {
			return "", err
		}
		if err := d.writeFile(swapStage, nil, 0o600); err != nil {
			return "", fmt.Errorf("create %s: %w", swapStage, err)
		}
		if err := d.run(ctx, "dd", "if=/dev/zero", "of="+swapStage, "bs=1M", fmt.Sprintf("count=%d", swapSizeMB), "status=none"); err != nil {
			d.run(ctx, "rm", "-f", swapStage) // best effort: free the half-written file
			return "", fmt.Errorf("allocate %d MB for swap: %w", swapSizeMB, err)
		}
		if err := d.run(ctx, "mkswap", swapStage); err != nil {
			return "", err
		}
		if err := d.run(ctx, "mv", swapStage, swapFile); err != nil {
			return "", err
		}
	}
	if _, err := d.readFile(d.paths.selinux); err == nil {
		if err := d.run(ctx, "restorecon", "-F", swapFile); err != nil {
			return "", err
		}
	}
	if err := d.run(ctx, "swapon", swapFile); err != nil {
		return "", fmt.Errorf("%s exists but could not be enabled as swap (remove it and run again if it is not swap): %w", swapFile, err)
	}
	if err := ensureSwapFstab(d); err != nil {
		return "", err
	}
	return fmt.Sprintf("created and enabled %d MB of swap in %s", swapSizeMB, swapFile), nil
}

// activeSwaps lists the first column of /proc/swaps, skipping its header.
func activeSwaps(procSwaps string) []string {
	var names []string
	for i, line := range strings.Split(procSwaps, "\n") {
		f := strings.Fields(line)
		if i == 0 || len(f) == 0 {
			continue
		}
		names = append(names, f[0])
	}
	return names
}

// ensureSwapFstab adds the swap file's fstab line once.
func ensureSwapFstab(d deployDeps) error {
	cur, err := d.readFile(d.paths.fstab)
	if err != nil {
		return fmt.Errorf("read %s: %w", d.paths.fstab, err)
	}
	for _, line := range strings.Split(string(cur), "\n") {
		f := strings.Fields(line)
		if len(f) >= 3 && f[0] == swapFile && f[2] == "swap" {
			return nil
		}
	}
	text := string(cur)
	if text != "" && !strings.HasSuffix(text, "\n") {
		text += "\n"
	}
	return d.writeFile(d.paths.fstab, []byte(text+swapFstab+"\n"), 0o644)
}
