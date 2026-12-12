//go:build ignore

// Builds dist/usagediff.html: one self-contained file holding the page, Go's
// wasm_exec.js and the checker compiled to WebAssembly (base64).
//
//	go run web/build.go [-version v0.1.0]
package main

import (
	"encoding/base64"
	"flag"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
)

func main() {
	version := flag.String("version", "dev", "version label shown on the page")
	flag.Parse()
	must(os.MkdirAll("dist", 0o755))
	tmp := filepath.Join(os.TempDir(), "usagediff.wasm")
	cmd := exec.Command("go", "build", "-trimpath", "-ldflags=-s -w", "-o", tmp, "./cmd/usagediff-wasm")
	cmd.Env = append(os.Environ(), "GOOS=js", "GOARCH=wasm")
	cmd.Stdout, cmd.Stderr = os.Stdout, os.Stderr
	must(cmd.Run())
	wasm, err := os.ReadFile(tmp)
	must(err)
	execJS, err := os.ReadFile(filepath.Join(runtime.GOROOT(), "lib", "wasm", "wasm_exec.js"))
	if err != nil { // Go < 1.24 kept it in misc/wasm
		execJS, err = os.ReadFile(filepath.Join(runtime.GOROOT(), "misc", "wasm", "wasm_exec.js"))
	}
	must(err)
	page, err := os.ReadFile("web/page.html")
	must(err)
	app, err := os.ReadFile("web/app.js")
	must(err)
	for _, s := range [][]byte{execJS, app} {
		if strings.Contains(string(s), "</script") {
			must(fmt.Errorf("script contains </script"))
		}
	}
	out := strings.NewReplacer(
		"{{VERSION}}", *version,
		"{{WASM_EXEC}}", string(execJS),
		"{{WASM_B64}}", base64.StdEncoding.EncodeToString(wasm),
		"{{APP_JS}}", string(app),
	).Replace(string(page))
	must(os.WriteFile("dist/usagediff.html", []byte(out), 0o644))

	// Website for GitHub Pages: landing page at /, the tool at /app.html.
	landing, err := os.ReadFile("web/landing.html")
	must(err)
	must(os.MkdirAll("dist/site", 0o755))
	must(os.WriteFile("dist/site/index.html", landing, 0o644))
	must(os.WriteFile("dist/site/app.html", []byte(out), 0o644))
	fmt.Printf("dist/usagediff.html  %.1f MB (wasm %.1f MB)\n", float64(len(out))/1e6, float64(len(wasm))/1e6)
}

func must(err error) {
	if err != nil {
		fmt.Fprintln(os.Stderr, "build:", err)
		os.Exit(1)
	}
}
