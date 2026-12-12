//go:build ignore

// Builds release artifacts into dist/: the CLI for five platforms, the
// single-file browser version, and SHA256SUMS.
//
//	go run release/build.go -version v0.1.0
package main

import (
	"crypto/sha256"
	"encoding/hex"
	"flag"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
)

var targets = [][2]string{
	{"windows", "amd64"}, {"darwin", "arm64"}, {"darwin", "amd64"}, {"linux", "amd64"}, {"linux", "arm64"},
}

func main() {
	version := flag.String("version", "dev", "version")
	flag.Parse()
	must(os.MkdirAll("dist", 0o755))
	for _, t := range targets {
		name := fmt.Sprintf("usagediff-%s-%s-%s", *version, t[0], t[1])
		if t[0] == "windows" {
			name += ".exe"
		}
		cmd := exec.Command("go", "build", "-trimpath", "-ldflags=-s -w", "-o", filepath.Join("dist", name), "./cmd/usagediff")
		cmd.Env = append(os.Environ(), "GOOS="+t[0], "GOARCH="+t[1], "CGO_ENABLED=0")
		cmd.Stdout, cmd.Stderr = os.Stdout, os.Stderr
		must(cmd.Run())
		fmt.Println("built", name)
	}
	web := exec.Command("go", "run", "web/build.go", "-version", *version)
	web.Stdout, web.Stderr = os.Stdout, os.Stderr
	must(web.Run())

	ents, err := os.ReadDir("dist")
	must(err)
	var names []string
	for _, e := range ents {
		if !e.IsDir() && e.Name() != "SHA256SUMS" && (strings.HasPrefix(e.Name(), "usagediff-"+*version) || e.Name() == "usagediff.html") {
			names = append(names, e.Name())
		}
	}
	sort.Strings(names)
	var sums strings.Builder
	for _, n := range names {
		b, err := os.ReadFile(filepath.Join("dist", n))
		must(err)
		h := sha256.Sum256(b)
		fmt.Fprintf(&sums, "%s  %s\n", hex.EncodeToString(h[:]), n)
	}
	must(os.WriteFile(filepath.Join("dist", "SHA256SUMS"), []byte(sums.String()), 0o644))
	fmt.Print(sums.String())
}

func must(err error) {
	if err != nil {
		fmt.Fprintln(os.Stderr, "release:", err)
		os.Exit(1)
	}
}
