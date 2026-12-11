// Command loci renders a Typst study file to HTML and serves it locally.
package main

import (
	"bytes"
	"cmp"
	_ "embed"
	"errors"
	"flag"
	"fmt"
	"hash/fnv"
	"html"
	"io"
	"log"
	"net"
	"net/http"
	"net/netip"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"time"
)

//go:embed web/loci.css
var css string

//go:embed web/loci.js
var js string

//go:embed web/loci-core.js
var core string

//go:embed web/loci-theme.js
var themeBoot string

//go:embed web/loci-reload.js
var reload string

//go:embed docs/logo/loci.svg
var favicon string

const usage = `usage: loci [-no-open] [-port N] [-theme NAME] [-ext EXT]... [-caffeinate] <file.typ>

  -no-open      do not open the browser
  -port N       listen on port N instead of the port derived from the file path
  -theme NAME   color theme until one is picked in the browser (default: $LOCI_THEME or loci)
  -ext EXT      also reload on changes to files like images, e.g. png (repeatable)
  -caffeinate   keep the machine awake while serving (macOS only, lid open)`

// themes are the color themes in web/loci.css. The first one is the default.
var themes = []string{
	"loci",
	"catppuccin",
	"gruvbox",
	"rose-pine",
	"tokyo-night",
	"solarized",
	"everforest",
}

// options is what the command line asks for.
type options struct {
	path       string
	port       int
	noOpen     bool
	theme      string
	exts       []string
	caffeinate bool
}

func parseArgs(args []string) (options, error) {
	opts := options{exts: []string{".typ"}}
	flags := flag.NewFlagSet("loci", flag.ContinueOnError)
	flags.SetOutput(io.Discard)
	flags.BoolVar(&opts.noOpen, "no-open", false, "")
	flags.IntVar(&opts.port, "port", 0, "")
	flags.BoolVar(&opts.caffeinate, "caffeinate", false, "")
	flags.StringVar(&opts.theme, "theme", cmp.Or(os.Getenv("LOCI_THEME"), themes[0]), "")
	flags.Func("ext", "", func(value string) error {
		ext := strings.TrimPrefix(value, ".")
		if ext == "" || strings.Contains(ext, "*") {
			return errors.New("not an extension")
		}
		opts.exts = append(opts.exts, "."+ext)
		return nil
	})
	if err := flags.Parse(
		args,
	); err != nil || flags.NArg() != 1 ||
		filepath.Ext(flags.Arg(0)) != ".typ" {
		return opts, errors.New(usage)
	}
	if opts.port < 0 || opts.port > 65535 {
		return opts, errors.New(usage)
	}
	if !slices.Contains(themes, opts.theme) {
		return opts, fmt.Errorf(
			"unknown theme %q, choose one of: %s",
			opts.theme,
			strings.Join(themes, ", "),
		)
	}
	opts.path = flags.Arg(0)
	return opts, nil
}

func main() {
	if err := run(os.Args[1:], openBrowser); err != nil {
		fmt.Fprintln(os.Stderr, "loci:", err)
		os.Exit(1)
	}
}

func run(args []string, open func(string) error) error {
	opts, err := parseArgs(args)
	if err != nil {
		return err
	}
	path := opts.path
	if _, err := render(path, opts.theme); err != nil {
		return err
	}
	listener, err := listen(path, opts.port)
	if err != nil {
		return err
	}
	if opts.caffeinate {
		if err := keepAwake(runtime.GOOS); err != nil {
			fmt.Fprintln(os.Stderr, "loci: could not keep the machine awake:", err)
		}
	}
	url := "http://" + listener.Addr().String()
	fmt.Println("serving", path, "at", url)
	if !opts.noOpen {
		if err := open(url); err != nil {
			fmt.Fprintln(os.Stderr, "loci: could not open browser:", err)
		}
	}
	logger := log.New(os.Stderr, "", log.Ltime)
	load := func() ([]byte, error) {
		start := time.Now()
		page, err := render(path, opts.theme)
		if err != nil {
			logger.Printf("compile failed:\n%v", err)
			return nil, err
		}
		logger.Printf("rendered in %v", time.Since(start).Round(time.Millisecond))
		return page, nil
	}
	return http.Serve(listener, handler(load, func() string { return stamp(path, opts.exts) }))
}

func stamp(path string, exts []string) string {
	entries, err := os.ReadDir(filepath.Dir(path))
	if err != nil {
		return ""
	}
	var latest int64
	var watched int
	for _, entry := range entries {
		if entry.IsDir() || !isWatched(entry.Name(), exts) {
			continue
		}
		info, err := entry.Info()
		if err != nil {
			continue
		}
		latest = max(latest, info.ModTime().UnixNano())
		watched++
	}
	return strconv.FormatInt(latest, 36) + "-" + strconv.Itoa(watched)
}

func isWatched(name string, exts []string) bool {
	return slices.ContainsFunc(exts, func(ext string) bool { return strings.HasSuffix(name, ext) })
}

// stableAddr derives the port from the file path. Browsers scope saved
// progress by origin, so a file must come back on the same port every run.
func stableAddr(absPath string) string {
	h := fnv.New32a()
	h.Write([]byte(absPath))
	return fmt.Sprintf("127.0.0.1:%d", 49152+h.Sum32()%16384)
}

func listen(path string, port int) (net.Listener, error) {
	if port != 0 {
		return net.Listen("tcp", net.JoinHostPort("127.0.0.1", strconv.Itoa(port)))
	}
	abs, err := filepath.Abs(path)
	if err != nil {
		return nil, err
	}
	listener, err := net.Listen("tcp", stableAddr(abs))
	if err != nil {
		fmt.Fprintln(
			os.Stderr,
			"loci: usual port is taken, progress from earlier runs is not available:",
			err,
		)
		return net.Listen("tcp", "127.0.0.1:0")
	}
	return listener, nil
}

// render compiles to stdout, so nothing is left on disk after shutdown.
// theme is the default until the reader picks one; it must be one of themes.
func render(path, theme string) ([]byte, error) {
	var stderr bytes.Buffer
	cmd := exec.Command("typst", "compile", "--features", "html", "--format", "html", path, "-")
	cmd.Stderr = &stderr
	page, err := cmd.Output()
	if err != nil {
		return nil, fmt.Errorf("typst: %w\n%s", err, stderr.String())
	}
	assets := `<meta name="text-scale" content="scale"><link rel="icon" href="/favicon.svg" type="image/svg+xml"><script data-default-theme="` + theme + `">` + themeBoot + `</script><style>` + css + `</style><script type="module">` + js + "</script><script>" + reload + "</script></head>"
	return bytes.Replace(page, []byte("</head>"), []byte(assets), 1), nil
}

// handler renders on every request, so reloading the page picks up edits.
// The page polls /stamp and reloads itself when the answer changes.
func handler(load func() ([]byte, error), stamp func() string) http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /{$}", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		page, err := load()
		if err != nil {
			w.WriteHeader(http.StatusInternalServerError)
			fmt.Fprintf(
				w,
				"<!doctype html><title>loci: compile error</title><link rel=\"icon\" href=\"/favicon.svg\" type=\"image/svg+xml\"><script>%s</script><pre>%s</pre>",
				reload,
				html.EscapeString(err.Error()),
			)
			return
		}
		w.Write(page)
	})
	mux.HandleFunc("GET /loci-core.js", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/javascript; charset=utf-8")
		fmt.Fprint(w, core)
	})
	mux.HandleFunc("GET /favicon.svg", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "image/svg+xml")
		fmt.Fprint(w, favicon)
	})
	mux.HandleFunc("GET /stamp", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		w.Header().Set("Cache-Control", "no-store")
		fmt.Fprint(w, stamp())
	})
	return localOnly(mux)
}

// localOnly rejects requests whose Host is not a loopback or tailnet name. The
// port is predictable, so a website could otherwise read the notes via DNS rebinding.
func localOnly(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		host, _, err := net.SplitHostPort(r.Host)
		if err != nil {
			host = r.Host
		}
		if !allowedHost(host) {
			http.Error(w, "forbidden host", http.StatusForbidden)
			return
		}
		next.ServeHTTP(w, r)
	})
}

var tailnetRange = netip.MustParsePrefix("100.64.0.0/10")

func allowedHost(host string) bool {
	host = strings.TrimSuffix(strings.ToLower(host), ".")
	if host == "localhost" || strings.HasSuffix(host, ".ts.net") {
		return true
	}
	ip, err := netip.ParseAddr(host)
	return err == nil && (ip.IsLoopback() || tailnetRange.Contains(ip))
}

func keepAwake(goos string) error {
	command, ok := caffeinateCommand(goos, os.Getpid())
	if !ok {
		return errors.New("-caffeinate works only on macOS")
	}
	return exec.Command(command[0], command[1:]...).Start()
}

func caffeinateCommand(goos string, pid int) ([]string, bool) {
	if goos != "darwin" {
		return nil, false
	}
	return []string{"caffeinate", "-i", "-w", strconv.Itoa(pid)}, true
}

func openBrowser(url string) error {
	command := browserCommand(runtime.GOOS, url)
	return exec.Command(command[0], command[1:]...).Start()
}

func browserCommand(goos, url string) []string {
	switch goos {
	case "darwin":
		return []string{"open", url}
	case "windows":
		return []string{"rundll32", "url.dll,FileProtocolHandler", url}
	default:
		return []string{"xdg-open", url}
	}
}
