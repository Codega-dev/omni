package main

import (
	"bytes"
	"log"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

const (
	mountRoot  = `29 1 8:1 / / rw,relatime - ext4 /dev/sda1 rw,discard`
	mountDrvfs = `130 80 0:68 / /mnt/c rw,noatime - 9p C:\134 rw,aname=drvfs;path=C:\;uid=1000;gid=1000;symlinkroot=/mnt/,cache=5,access=client,msize=65536,trans=fd,rfd=6,wfd=6`
)

func TestNoModeStorage(t *testing.T) {
	meta := strings.Replace(mountDrvfs, "aname=drvfs;", "aname=drvfs;metadata;", 1)
	inner := `140 130 0:70 / /mnt/c/Users/ext rw - ext4 /dev/sdb1 rw`
	spaced := `150 29 0:71 / /mnt/my\040drive rw - 9p D:\134 rw,aname=drvfs;path=D:\;uid=1000`
	tests := []struct {
		name, info, path string
		want             bool
	}{
		{"drvfs without metadata", mountRoot + "\n" + mountDrvfs, "/mnt/c/Users/x/.env", true},
		{"drvfs with metadata", mountRoot + "\n" + meta, "/mnt/c/Users/x/.env", false},
		{"ext4 root", mountRoot, "/home/rick/.env", false},
		{"path outside the drive", mountRoot + "\n" + mountDrvfs, "/home/rick/.env", false},
		{"longer mount point wins", mountRoot + "\n" + mountDrvfs + "\n" + inner, "/mnt/c/Users/ext/.env", false},
		{"sibling prefix is not under mount", mountRoot + "\n" + mountDrvfs, "/mnt/cat/.env", false},
		{"escaped space", mountRoot + "\n" + spaced, "/mnt/my drive/.env", true},
		{"garbage", "not a mount line\n\n", "/mnt/c/.env", false},
		{"empty", "", "/mnt/c/.env", false},
	}
	for _, tc := range tests {
		if got := noModeStorage(tc.info, tc.path); got != tc.want {
			t.Errorf("%s: got %v, want %v", tc.name, got, tc.want)
		}
	}
}

func TestWarnLooseSecretsFileStillWarns(t *testing.T) {
	p := filepath.Join(t.TempDir(), "secrets.env")
	if err := os.WriteFile(p, []byte("A=b\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(p, 0o644); err != nil {
		t.Fatal(err)
	}
	if abs, _ := filepath.Abs(p); strings.HasPrefix(abs, "/mnt/") {
		t.Skip("temp dir on a mount that may not store modes")
	}
	var buf bytes.Buffer
	log.SetOutput(&buf)
	defer log.SetOutput(os.Stderr)
	warnLooseSecretsFile(p)
	if !strings.Contains(buf.String(), "should be 0600") {
		t.Errorf("no warning logged: %q", buf.String())
	}
}
