package main

import (
	"bytes"
	"flag"
	"fmt"
	"io"
	urlpkg "net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
)

const defaultUserAgent = "Mozilla/5.0 (Windows NT 10.0; rv:78.0) Gecko/20100101 Firefox/78.0"

// zeroSHA1 is the null object id; it appears in `.git/logs/HEAD` and must not
// be requested.
const zeroSHA1 = "0000000000000000000000000000000000000000"

// Config holds the validated command-line options.
type Config struct {
	URL                   string
	Directory             string
	Jobs                  int
	Retry                 int
	Timeout               int
	Headers               map[string]string
	Branches              []string
	Proxy                 string // normalized URL, e.g. "socks5://host:port"
	ClientCertP12         string
	ClientCertP12Password string
	Method                string
	AnyStatus             bool
	SkipVerify            bool
	MaxSize               int64 // maximum response body size in bytes, 0 = unlimited
	Help                  bool  // -h/--help was given
}

// stringSlice collects repeatable flags such as -H and -b.
type stringSlice []string

func (s *stringSlice) String() string { return strings.Join(*s, ",") }
func (s *stringSlice) Set(v string) error {
	*s = append(*s, v)
	return nil
}

var (
	headRegex    = regexp.MustCompile(`^(?:ref:.*|[0-9a-f]{40})$`)
	branchRegex  = regexp.MustCompile(`^[A-Za-z0-9\-\._]+$`)
	infoPacksSha = regexp.MustCompile(`pack-([a-f0-9]{40})\.pack`)
)

// normalizeURL strips trailing slashes, "HEAD" and ".git" suffixes.
func normalizeURL(url string) string {
	url = strings.TrimRight(url, "/")
	if strings.HasSuffix(url, "HEAD") {
		url = url[:len(url)-4]
	}
	url = strings.TrimRight(url, "/")
	if strings.HasSuffix(url, ".git") {
		url = url[:len(url)-4]
	}
	url = strings.TrimRight(url, "/")
	return url
}

// gitCheckoutEnv returns the environment for the final `git checkout .`,
// hardened so that user/system git configuration of the machine cannot be
// used to execute code while operating on an untrusted repository.
func gitCheckoutEnv(proxy string) []string {
	env := append(os.Environ(),
		"GIT_CONFIG_NOSYSTEM=1",         // ignore /etc/gitconfig
		"GIT_CONFIG_GLOBAL="+os.DevNull, // ignore ~/.gitconfig
		"GIT_ATTR_NOSYSTEM=1",           // ignore system gitattributes
		"GIT_TERMINAL_PROMPT=0",         // never prompt for credentials
	)
	if proxy != "" {
		env = append(env, "ALL_PROXY="+proxy)
	}
	return env
}

// gitCheckout runs `git checkout .` with explicit repository and work-tree
// paths so configuration cannot redirect writes outside directory.
func gitCheckout(directory, proxy string) error {
	absDirectory, err := filepath.Abs(directory)
	if err != nil {
		return err
	}
	cmd := exec.Command("git",
		"--git-dir="+filepath.Join(absDirectory, ".git"),
		"--work-tree="+absDirectory,
		"-c", "core.bare=false",
		"checkout", ".",
	)
	cmd.Dir = absDirectory
	cmd.Env = gitCheckoutEnv(proxy)
	return cmd.Run()
}

// ensureGitDirs creates the directories git requires to recognize a
// repository. Repositories whose refs are all packed (git pack-refs) never
// produce any file under `.git/refs` during the download, so the directory has
// to be created explicitly; without it git reports "not a git repository".
func ensureGitDirs(directory string) error {
	for _, dir := range []string{
		filepath.Join(directory, ".git", "refs"),
		filepath.Join(directory, ".git", "objects"),
	} {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			return err
		}
	}
	return nil
}

// sanitizeAndCheckout sanitizes `.git/config` and restores the working tree.
// A missing config is reported instead of silently running git on a partial
// repository.
func sanitizeAndCheckout(cfg *Config) error {
	configPath := filepath.Join(cfg.Directory, ".git", "config")
	if !fileExists(configPath) {
		return fmt.Errorf("%s not found; skipping git checkout", configPath)
	}

	if err := ensureGitDirs(cfg.Directory); err != nil {
		return err
	}

	printf("[*] Sanitizing .git/config\n")
	if err := sanitizeFile(configPath); err != nil {
		return fmt.Errorf("failed to sanitize %s: %w", configPath, err)
	}
	printf("[*] Running git checkout .\n")
	return gitCheckout(cfg.Directory, cfg.Proxy)
}

// objectSHAs scans whitespace-delimited Git metadata for SHA1s, including
// peeled packed refs, and skips the null object id.
func objectSHAs(paths []string) map[string]bool {
	objs := make(map[string]bool)
	for _, path := range paths {
		content, err := os.ReadFile(path)
		if err != nil {
			continue
		}
		for _, field := range strings.Fields(string(content)) {
			candidate := strings.TrimPrefix(field, "^")
			if candidate == zeroSHA1 || !isSHA1(candidate) {
				continue
			}
			objs[candidate] = true
		}
	}
	return objs
}

// fetchGit dumps a git repository into the output directory.
func fetchGit(cfg *Config) int {
	if cfg.Jobs < 1 || cfg.Retry < 1 || cfg.Timeout < 1 {
		eprintf("error: invalid jobs/retry/timeout\n")
		return 1
	}
	if !idempotentMethods[cfg.Method] && cfg.Retry > 1 {
		eprintf("[!] --retry is ignored for non-idempotent method %s\n", cfg.Method)
	}

	client, err := newHTTPClient(cfg)
	if err != nil {
		eprintf("error: %s\n", err)
		return 1
	}
	f := &fetcher{cfg: cfg, client: client}

	if entries, _ := os.ReadDir(cfg.Directory); len(entries) > 0 {
		eprintf("[!] Destination '%s' is not empty, existing files are kept\n", cfg.Directory)
	}

	// find base url
	cfg.URL = normalizeURL(cfg.URL)

	// check for /.git/HEAD
	printf("[*] Testing %s/.git/HEAD ... ", cfg.URL)
	resp, err := f.request(".git/HEAD")
	if err != nil {
		printf("\nerror: Unable to connect to %s. Error: %s\n", cfg.URL, err)
		return 1
	}
	printf("[%d]\n", resp.StatusCode)

	if valid, reason := verifyResponse(resp, cfg.AnyStatus); !valid {
		f.reject(resp, ".git/HEAD", reason)
		resp.Body.Close()
		return 1
	}
	body, err := readResponseBody(resp.Body, cfg.MaxSize)
	resp.Body.Close()
	if err != nil {
		eprintf("error: Unable to read %s/.git/HEAD: %s\n", cfg.URL, err)
		return 1
	}
	if !headRegex.MatchString(strings.TrimSpace(string(body))) {
		eprintf("error: %s/.git/HEAD is not a git HEAD file\n", cfg.URL)
		return 1
	}

	// check for directory listing
	printf("[*] Testing %s/.git/ ... ", cfg.URL)
	resp, err = f.request(".git/")
	if err != nil {
		printf("\nerror: Unable to connect to %s. Error: %s\n", cfg.URL, err)
		return 1
	}
	printf("[%d]\n", resp.StatusCode)

	if (resp.StatusCode == 200 || cfg.AnyStatus) && isHTML(resp) {
		body, err := readResponseBody(resp.Body, cfg.MaxSize)
		resp.Body.Close()
		if err != nil {
			eprintf("error: Unable to read %s/.git/: %s\n", cfg.URL, err)
			return 1
		}
		indexed := getIndexedFiles(bytes.NewReader(body))
		for _, file := range indexed {
			if file != "HEAD" {
				continue
			}

			printf("[*] Fetching .git recursively\n")
			processTasks(
				[]string{".git/", ".gitignore"},
				nil,
				cfg.Jobs,
				f.recursiveDownloadTask,
			)

			if err := sanitizeAndCheckout(cfg); err != nil {
				eprintf("error: %s\n", err)
				return 1
			}
			return f.result()
		}
	}
	if resp.Body != nil {
		resp.Body.Close()
	}

	// no directory listing
	printf("[*] Fetching common files\n")
	tasks := []string{
		".gitignore",
		".git/COMMIT_EDITMSG",
		".git/description",
		".git/hooks/applypatch-msg.sample",
		".git/hooks/commit-msg.sample",
		".git/hooks/post-commit.sample",
		".git/hooks/post-receive.sample",
		".git/hooks/post-update.sample",
		".git/hooks/pre-applypatch.sample",
		".git/hooks/pre-commit.sample",
		".git/hooks/pre-push.sample",
		".git/hooks/pre-rebase.sample",
		".git/hooks/pre-receive.sample",
		".git/hooks/prepare-commit-msg.sample",
		".git/hooks/update.sample",
		".git/index",
		".git/info/exclude",
		".git/objects/info/packs",
	}
	processTasks(tasks, nil, cfg.Jobs, f.downloadTask)

	// find refs
	printf("[*] Finding refs/\n")
	tasks = []string{
		".git/FETCH_HEAD",
		".git/HEAD",
		".git/ORIG_HEAD",
		".git/config",
		".git/info/refs",
		".git/logs/HEAD",
		".git/logs/refs/heads/main",
		".git/logs/refs/heads/master",
		".git/logs/refs/heads/staging",
		".git/logs/refs/heads/production",
		".git/logs/refs/heads/development",
		".git/logs/refs/remotes/origin/HEAD",
		".git/logs/refs/remotes/origin/main",
		".git/logs/refs/remotes/origin/master",
		".git/logs/refs/remotes/origin/staging",
		".git/logs/refs/remotes/origin/production",
		".git/logs/refs/remotes/origin/development",
		".git/logs/refs/stash",
		".git/packed-refs",
		".git/refs/heads/main",
		".git/refs/heads/master",
		".git/refs/heads/staging",
		".git/refs/heads/production",
		".git/refs/heads/development",
		".git/refs/remotes/origin/HEAD",
		".git/refs/remotes/origin/main",
		".git/refs/remotes/origin/master",
		".git/refs/remotes/origin/staging",
		".git/refs/remotes/origin/production",
		".git/refs/remotes/origin/development",
		".git/refs/stash",
		".git/refs/wip/wtree/refs/heads/main",
		".git/refs/wip/wtree/refs/heads/master",
		".git/refs/wip/wtree/refs/heads/staging",
		".git/refs/wip/wtree/refs/heads/production",
		".git/refs/wip/wtree/refs/heads/development",
		".git/refs/wip/index/refs/heads/main",
		".git/refs/wip/index/refs/heads/master",
		".git/refs/wip/index/refs/heads/staging",
		".git/refs/wip/index/refs/heads/production",
		".git/refs/wip/index/refs/heads/development",
	}

	// include user-specified branches
	for _, branch := range cfg.Branches {
		if !branchRegex.MatchString(branch) {
			eprintf("[!] Ignoring invalid branch name '%s' (only [A-Za-z0-9-._] allowed)\n", branch)
			continue
		}
		tasks = append(tasks,
			".git/logs/refs/heads/"+branch,
			".git/refs/heads/"+branch,
			".git/logs/refs/remotes/origin/"+branch,
			".git/refs/remotes/origin/"+branch,
			".git/refs/wip/wtree/refs/heads/"+branch,
			".git/refs/wip/index/refs/heads/"+branch,
		)
	}

	processTasks(tasks, nil, cfg.Jobs, f.findRefsTask)

	// find packs
	printf("[*] Finding packs\n")
	tasks = nil

	infoPacksPath := filepath.Join(cfg.Directory, ".git", "objects", "info", "packs")
	if content, err := os.ReadFile(infoPacksPath); err == nil {
		for _, m := range infoPacksSha.FindAllStringSubmatch(string(content), -1) {
			tasks = append(tasks,
				".git/objects/pack/pack-"+m[1]+".idx",
				".git/objects/pack/pack-"+m[1]+".pack",
			)
		}
	}

	processTasks(tasks, nil, cfg.Jobs, f.requiredDownloadTask)

	// find objects
	printf("[*] Finding objects\n")
	packedObjs := make(map[string]bool)

	// .git/HEAD, .git/packed-refs, .git/info/refs, .git/refs/*, .git/logs/*
	files := []string{
		filepath.Join(cfg.Directory, ".git", "HEAD"),
		filepath.Join(cfg.Directory, ".git", "packed-refs"),
		filepath.Join(cfg.Directory, ".git", "info", "refs"),
		filepath.Join(cfg.Directory, ".git", "FETCH_HEAD"),
		filepath.Join(cfg.Directory, ".git", "ORIG_HEAD"),
	}
	for _, subdir := range []string{"refs", "logs"} {
		root := filepath.Join(cfg.Directory, ".git", subdir)
		filepath.Walk(root, func(path string, info os.FileInfo, err error) error {
			if err == nil && info.Mode().IsRegular() {
				files = append(files, path)
			}
			return nil
		})
	}

	objs := objectSHAs(files)

	// use .git/index to find objects
	indexPath := filepath.Join(cfg.Directory, ".git", "index")
	if fileExists(indexPath) {
		// A corrupt/garbage index (e.g. an error page saved via --any-status)
		// marks the dump incomplete but does not stop discovery from other sources.
		if entries, err := indexObjects(indexPath); err != nil {
			f.failRequired()
			eprintf("[!] Skipping unparseable .git/index: %s\n", err)
		} else {
			for _, obj := range entries {
				objs[obj] = true
			}
		}
	}

	// use packs to find more objects to fetch, and objects that are packed
	packDir := filepath.Join(cfg.Directory, ".git", "objects", "pack")
	if entries, err := os.ReadDir(packDir); err == nil {
		for _, entry := range entries {
			name := entry.Name()
			if !strings.HasPrefix(name, "pack-") || !strings.HasSuffix(name, ".pack") {
				continue
			}
			packPath := filepath.Join(packDir, name)
			idxPath := filepath.Join(packDir, strings.TrimSuffix(name, ".pack")+".idx")
			// A corrupt pack/idx marks the dump incomplete but discovery continues.
			packed, referenced, err := packObjects(packPath, idxPath)
			if err != nil {
				f.failRequired()
				eprintf("[!] Skipping unparseable pack %s: %s\n", name, err)
				continue
			}
			for _, obj := range packed {
				packedObjs[obj] = true
			}
			for _, obj := range referenced {
				objs[obj] = true
			}
		}
	}

	// fetch all objects
	printf("[*] Fetching objects\n")
	tasks = nil
	for obj := range objs {
		tasks = append(tasks, obj)
	}
	done := make([]string, 0, len(packedObjs))
	for obj := range packedObjs {
		done = append(done, obj)
	}
	processTasks(tasks, done, cfg.Jobs, f.findObjectsTask)

	// git checkout
	if err := sanitizeAndCheckout(cfg); err != nil {
		eprintf("error: %s\n", err)
		return 1
	}
	return f.result()
}

// cliFlags holds the raw command-line values before validation.
type cliFlags struct {
	Config    Config
	Proxy     string
	UserAgent string
	Headers   stringSlice
	Branches  stringSlice
}

// newFlagSet registers all flags on a fresh FlagSet. Parse errors are
// discarded: main prints its own diagnostics and usage.
func newFlagSet(f *cliFlags) *flag.FlagSet {
	fs := flag.NewFlagSet("git-dumper", flag.ContinueOnError)
	fs.SetOutput(io.Discard)

	fs.StringVar(&f.Proxy, "proxy", "", "use the specified proxy")
	fs.StringVar(&f.Config.Method, "X", "GET", "HTTP method to use for all requests (e.g. GET, POST)")
	fs.StringVar(&f.Config.Method, "method", "GET", "HTTP method to use for all requests (e.g. GET, POST)")
	fs.BoolVar(&f.Config.AnyStatus, "any-status", false, "accept any HTTP status code as long as the body is non-empty and not HTML")
	fs.BoolVar(&f.Config.SkipVerify, "k", false, "skip TLS certificate verification (like curl -k)")
	fs.BoolVar(&f.Config.SkipVerify, "insecure", false, "skip TLS certificate verification (like curl -k)")
	fs.StringVar(&f.Config.ClientCertP12, "client-cert-p12", "", "client certificate in PKCS#12")
	fs.StringVar(&f.Config.ClientCertP12Password, "client-cert-p12-password", "", "password for the client certificate")
	fs.IntVar(&f.Config.Jobs, "j", 10, "number of simultaneous requests")
	fs.IntVar(&f.Config.Jobs, "jobs", 10, "number of simultaneous requests")
	fs.IntVar(&f.Config.Retry, "r", 3, "number of request attempts before giving up")
	fs.IntVar(&f.Config.Retry, "retry", 3, "number of request attempts before giving up")
	fs.IntVar(&f.Config.Timeout, "t", 3, "maximum time in seconds before giving up")
	fs.IntVar(&f.Config.Timeout, "timeout", 3, "maximum time in seconds before giving up")
	fs.Int64Var(&f.Config.MaxSize, "max-size", 0, "maximum response size to download in bytes (0 = unlimited)")
	fs.StringVar(&f.UserAgent, "u", defaultUserAgent, "user-agent to use for requests")
	fs.StringVar(&f.UserAgent, "user-agent", defaultUserAgent, "user-agent to use for requests")
	fs.Var(&f.Headers, "H", "additional http headers, e.g `NAME=VALUE`")
	fs.Var(&f.Headers, "header", "additional http headers, e.g `NAME=VALUE`")
	fs.Var(&f.Branches, "b", "additional branch names to check for, e.g. `-b dev -b prod`")
	fs.Var(&f.Branches, "branch", "additional branch names to check for, e.g. `-b dev -b prod`")
	fs.BoolVar(&f.Config.Help, "h", false, "show this help message and exit")
	fs.BoolVar(&f.Config.Help, "help", false, "show this help message and exit")

	return fs
}

// printUsage prints the command-line usage and all flags.
func printUsage(w io.Writer) {
	fmt.Fprintf(w, "usage: git-dumper [options] URL DIR\n\nDump a git repository from a website.\n\noptions:\n")
	var f cliFlags
	fs := newFlagSet(&f)
	fs.SetOutput(w)
	fs.PrintDefaults()
}

// normalizeProxy validates and converts the supported shorthand proxy forms
// to an absolute proxy URL.
func normalizeProxy(raw string) (string, error) {
	if strings.HasPrefix(raw, "socks5:") && !strings.HasPrefix(raw, "socks5://") {
		raw = "socks5://" + strings.TrimPrefix(raw, "socks5:")
	} else if strings.HasPrefix(raw, "socks4:") && !strings.HasPrefix(raw, "socks4://") {
		raw = "socks4://" + strings.TrimPrefix(raw, "socks4:")
	} else if !strings.Contains(raw, "://") {
		raw = "socks5://" + raw
	}

	proxyURL, err := urlpkg.Parse(raw)
	if err != nil {
		return "", err
	}
	switch proxyURL.Scheme {
	case "http", "socks4", "socks5":
	default:
		return "", fmt.Errorf("unsupported scheme %q", proxyURL.Scheme)
	}
	if proxyURL.Hostname() == "" || proxyURL.Port() == "" {
		return "", fmt.Errorf("host and port are required")
	}
	port, err := strconv.Atoi(proxyURL.Port())
	if err != nil || port < 1 || port > 65535 {
		return "", fmt.Errorf("invalid port %q", proxyURL.Port())
	}
	if proxyURL.Scheme == "socks4" && proxyURL.User != nil {
		return "", fmt.Errorf("SOCKS4 user information is not supported")
	}
	if proxyURL.Path != "" && proxyURL.Path != "/" {
		return "", fmt.Errorf("proxy path is not supported")
	}
	if proxyURL.RawQuery != "" || proxyURL.Fragment != "" {
		return "", fmt.Errorf("proxy query and fragment are not supported")
	}
	return proxyURL.String(), nil
}

// parseArgs parses and validates the command line. Like argparse it accepts
// flags and positional arguments in any order. The returned Config has Help
// set when -h/--help was given.
func parseArgs(args []string) (*Config, error) {
	var f cliFlags
	fs := newFlagSet(&f)

	// argparse accepts flags and positional arguments in any order, while
	// FlagSet.Parse stops at the first positional argument; re-parse in a
	// loop to match that behavior.
	var positional []string
	rest := args
	for len(rest) > 0 {
		if err := fs.Parse(rest); err != nil {
			return nil, err
		}
		rest = fs.Args()
		if len(rest) > 0 {
			positional = append(positional, rest[0])
			rest = rest[1:]
		}
	}

	cfg := &f.Config
	if cfg.Help {
		return cfg, nil
	}

	if len(positional) != 2 {
		return nil, fmt.Errorf("expected URL and DIR arguments, got %d", len(positional))
	}
	cfg.URL = positional[0]
	cfg.Directory = positional[1]

	// method
	cfg.Method = strings.ToUpper(cfg.Method)

	// jobs
	if cfg.Jobs < 1 {
		return nil, fmt.Errorf("invalid number of jobs, got `%d`", cfg.Jobs)
	}

	// retry
	if cfg.Retry < 1 {
		return nil, fmt.Errorf("invalid number of retries, got `%d`", cfg.Retry)
	}

	// timeout
	if cfg.Timeout < 1 {
		return nil, fmt.Errorf("invalid timeout, got `%d`", cfg.Timeout)
	}

	// max-size
	if cfg.MaxSize < 0 {
		return nil, fmt.Errorf("invalid max-size, got `%d`", cfg.MaxSize)
	}

	// header
	cfg.Headers = map[string]string{"User-Agent": f.UserAgent}
	for _, header := range f.Headers {
		tokens := strings.SplitN(header, "=", 2)
		if len(tokens) != 2 {
			return nil, fmt.Errorf("http header must have the form NAME=VALUE, got `%s`", header)
		}
		cfg.Headers[strings.TrimSpace(tokens[0])] = strings.TrimSpace(tokens[1])
	}
	cfg.Branches = f.Branches

	// proxy
	if f.Proxy != "" {
		proxy, err := normalizeProxy(f.Proxy)
		if err != nil {
			return nil, fmt.Errorf("invalid proxy, got `%s`: %w", f.Proxy, err)
		}
		cfg.Proxy = proxy
	}

	// output directory
	if err := os.MkdirAll(cfg.Directory, 0o755); err != nil {
		return nil, fmt.Errorf("`%s` is not a directory", cfg.Directory)
	}
	if info, err := os.Stat(cfg.Directory); err != nil || !info.IsDir() {
		return nil, fmt.Errorf("`%s` is not a directory", cfg.Directory)
	}

	// client certificate
	if cfg.ClientCertP12 != "" {
		if !fileExists(cfg.ClientCertP12) {
			return nil, fmt.Errorf("client certificate `%s` does not exist or is not a file", cfg.ClientCertP12)
		}
		if cfg.ClientCertP12Password == "" {
			return nil, fmt.Errorf("client certificate password is required")
		}
	}

	return cfg, nil
}

func main() {
	cfg, err := parseArgs(os.Args[1:])
	if err != nil {
		printUsage(os.Stderr)
		eprintf("error: %s\n", err)
		os.Exit(2)
	}
	if cfg.Help {
		printUsage(os.Stdout)
		os.Exit(0)
	}

	os.Exit(fetchGit(cfg))
}
