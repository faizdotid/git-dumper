package main

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"math"
	"mime"
	"net/http"
	urlpkg "net/url"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync/atomic"

	"golang.org/x/net/html"
)

// fetcher carries the shared state used by all workers. Unlike the Python
// version (one requests.Session per process), a single http.Client is safe
// for concurrent use and is shared by all goroutines.
type fetcher struct {
	cfg              *Config
	client           *http.Client
	requiredFailures atomic.Int32
}

func (f *fetcher) failRequired() {
	f.requiredFailures.Add(1)
}

func (f *fetcher) result() int {
	if failures := f.requiredFailures.Load(); failures > 0 {
		eprintf("[!] Dump incomplete: %d required operation(s) failed\n", failures)
		return 1
	}
	return 0
}

func isHTML(resp *http.Response) bool {
	contentType := resp.Header.Get("Content-Type")
	mediaType, _, err := mime.ParseMediaType(contentType)
	if err == nil {
		return strings.EqualFold(mediaType, "text/html")
	}
	baseType := strings.TrimSpace(strings.SplitN(contentType, ";", 2)[0])
	return strings.EqualFold(baseType, "text/html")
}

// rejectReason describes why a response was rejected. The format string takes
// the request URL and path first, followed by any extra args.
type rejectReason struct {
	format string
	args   []interface{}
}

// verifyResponse mirrors the Python verify_response(). It returns false and a
// reason when the response should be rejected.
func verifyResponse(resp *http.Response, anyStatus bool) (bool, *rejectReason) {
	if !anyStatus && resp.StatusCode != 200 {
		return false, &rejectReason{
			format: "[-] %s/%s: unexpected HTTP status %d\n",
			args:   []interface{}{resp.StatusCode},
		}
	}
	if resp.Header.Get("Content-Length") == "0" {
		return false, &rejectReason{format: "[-] %s/%s: zero-length body (nothing to save)\n"}
	}
	if isHTML(resp) {
		return false, &rejectReason{
			format: "[-] %s/%s: responded with HTML (%s), not a git file\n",
			args:   []interface{}{resp.Header.Get("Content-Type")},
		}
	}
	return true, nil
}

var errEmptyResponse = errors.New("zero-length body (nothing to save)")

// readResponseBody reads a non-empty body while enforcing the maximum size.
func readResponseBody(body io.Reader, maxSize int64) ([]byte, error) {
	var reader io.Reader = body
	if maxSize > 0 && maxSize < math.MaxInt64 {
		reader = io.LimitReader(body, maxSize+1)
	}
	data, err := io.ReadAll(reader)
	if err != nil {
		return nil, err
	}
	if maxSize > 0 && int64(len(data)) > maxSize {
		return nil, fmt.Errorf("response exceeds --max-size (%d bytes)", maxSize)
	}
	if len(data) == 0 {
		return nil, errEmptyResponse
	}
	return data, nil
}

func (f *fetcher) reject(resp *http.Response, path string, reason *rejectReason) {
	// drain the (usually small) error body so the connection can be reused;
	// undrained bodies force a new TCP connection for the next request
	io.Copy(io.Discard, io.LimitReader(resp.Body, 1<<20))

	args := append([]interface{}{f.cfg.URL, path}, reason.args...)
	eprintf(reason.format, args...)
}

// writeResponse streams a non-empty response body to directory/path. When
// cfg.MaxSize > 0, oversized responses are rejected and the partial file is
// removed. Empty responses and write/close errors also remove the file.
func (f *fetcher) writeResponse(resp *http.Response, path string) error {
	abspath, err := filepath.Abs(filepath.Join(f.cfg.Directory, path))
	if err != nil {
		return err
	}
	if err := createIntermediateDirs(abspath); err != nil {
		return err
	}

	out, err := os.Create(abspath)
	if err != nil {
		return err
	}

	var reader io.Reader = resp.Body
	if f.cfg.MaxSize > 0 && f.cfg.MaxSize < math.MaxInt64 {
		reader = io.LimitReader(resp.Body, f.cfg.MaxSize+1)
	}
	n, err := io.Copy(out, reader)
	if err != nil {
		out.Close()
		os.Remove(abspath)
		return err
	}
	if f.cfg.MaxSize > 0 && n > f.cfg.MaxSize {
		out.Close()
		os.Remove(abspath)
		return fmt.Errorf("response exceeds --max-size (%d bytes)", f.cfg.MaxSize)
	}
	if n == 0 {
		out.Close()
		os.Remove(abspath)
		return errEmptyResponse
	}
	if err := out.Close(); err != nil {
		os.Remove(abspath)
		return err
	}
	return nil
}

// getIndexedFiles returns all the files in a directory index webpage.
func getIndexedFiles(body io.Reader) []string {
	doc, err := html.Parse(body)
	if err != nil {
		return nil
	}

	var files []string
	var walk func(n *html.Node)
	walk = func(n *html.Node) {
		if n.Type == html.ElementNode && n.Data == "a" {
			for _, attr := range n.Attr {
				if attr.Key != "href" {
					continue
				}
				u, err := urlpkg.Parse(attr.Val)
				if err != nil {
					continue
				}
				if u.Path != "" && isSafePath(u.Path) &&
					u.Scheme == "" && u.Host == "" {
					files = append(files, u.Path)
				}
			}
		}
		for c := n.FirstChild; c != nil; c = c.NextSibling {
			walk(c)
		}
	}
	walk(doc)

	return files
}

// downloadTask downloads an optional discovery file (DownloadWorker).
func (f *fetcher) downloadTask(path string) []string {
	return f.download(path, false)
}

// requiredDownloadTask downloads a file whose absence makes the dump incomplete.
func (f *fetcher) requiredDownloadTask(path string) []string {
	return f.download(path, true)
}

func (f *fetcher) download(path string, required bool) []string {
	if fileExists(filepath.Join(f.cfg.Directory, path)) {
		printf("[=] Already downloaded %s/%s\n", f.cfg.URL, path)
		return nil
	}

	resp, err := f.request(path)
	if err != nil {
		if required {
			f.failRequired()
		}
		eprintf("[-] %s/%s: request failed: %s\n", f.cfg.URL, path, err)
		return nil
	}
	defer resp.Body.Close()

	printf("[*] Fetching %s/%s [%d]\n", f.cfg.URL, path, resp.StatusCode)

	if valid, reason := verifyResponse(resp, f.cfg.AnyStatus); !valid {
		if required {
			f.failRequired()
		}
		f.reject(resp, path, reason)
		return nil
	}

	if err := f.writeResponse(resp, path); err != nil {
		if required {
			f.failRequired()
		}
		eprintf("[-] %s/%s: failed to write to disk: %s\n", f.cfg.URL, path, err)
	}
	return nil
}

// recursiveDownloadTask downloads a directory recursively (RecursiveDownloadWorker).
func (f *fetcher) recursiveDownloadTask(path string) []string {
	required := path != ".gitignore"
	if fileExists(filepath.Join(f.cfg.Directory, path)) {
		printf("[=] Already downloaded %s/%s\n", f.cfg.URL, path)
		return nil
	}

	resp, err := f.request(path)
	if err != nil {
		if required {
			f.failRequired()
		}
		eprintf("[-] %s/%s: request failed: %s\n", f.cfg.URL, path, err)
		return nil
	}
	defer resp.Body.Close()

	printf("[*] Fetching %s/%s [%d]\n", f.cfg.URL, path, resp.StatusCode)

	// a redirect to path + "/" means path is a directory
	if (resp.StatusCode == 301 || resp.StatusCode == 302) &&
		strings.HasSuffix(resp.Header.Get("Location"), path+"/") {
		return []string{path + "/"}
	}

	if strings.HasSuffix(path, "/") { // directory index
		if !isHTML(resp) {
			if required {
				f.failRequired()
			}
			eprintf("[-] %s/%s: expected HTML directory index, got %s\n", f.cfg.URL, path, resp.Header.Get("Content-Type"))
			return nil
		}

		body, err := readResponseBody(resp.Body, f.cfg.MaxSize)
		if err != nil {
			if required {
				f.failRequired()
			}
			eprintf("[-] %s/%s: failed to read directory index: %s\n", f.cfg.URL, path, err)
			return nil
		}
		var tasks []string
		for _, filename := range getIndexedFiles(bytes.NewReader(body)) {
			tasks = append(tasks, path+filename)
		}
		return tasks
	}

	// file
	if valid, reason := verifyResponse(resp, f.cfg.AnyStatus); !valid {
		if required {
			f.failRequired()
		}
		f.reject(resp, path, reason)
		return nil
	}

	if err := f.writeResponse(resp, path); err != nil {
		if required {
			f.failRequired()
		}
		eprintf("[-] %s/%s: failed to write to disk: %s\n", f.cfg.URL, path, err)
	}
	return nil
}

var refRegex = regexp.MustCompile(`refs(/[a-zA-Z0-9\-\.\_\*]+)+`)

// findRefsTask finds refs/ mentioned in fetched files (FindRefsWorker).
func (f *fetcher) findRefsTask(path string) []string {
	required := path == ".git/HEAD" || path == ".git/config"
	resp, err := f.request(path)
	if err != nil {
		if required {
			f.failRequired()
		}
		eprintf("[-] %s/%s: request failed: %s\n", f.cfg.URL, path, err)
		return nil
	}
	defer resp.Body.Close()

	printf("[*] Fetching %s/%s [%d]\n", f.cfg.URL, path, resp.StatusCode)

	if valid, reason := verifyResponse(resp, f.cfg.AnyStatus); !valid {
		if required {
			f.failRequired()
		}
		f.reject(resp, path, reason)
		return nil
	}

	body, err := readResponseBody(resp.Body, f.cfg.MaxSize)
	if err != nil {
		if required {
			f.failRequired()
		}
		eprintf("[-] %s/%s: failed to read response body: %s\n", f.cfg.URL, path, err)
		return nil
	}

	abspath, err := filepath.Abs(filepath.Join(f.cfg.Directory, path))
	if err != nil {
		f.failRequired()
		eprintf("[-] %s/%s: failed to resolve destination: %s\n", f.cfg.URL, path, err)
		return nil
	}
	if err := createIntermediateDirs(abspath); err != nil {
		f.failRequired()
		eprintf("[-] %s/%s: failed to create destination directories: %s\n", f.cfg.URL, path, err)
		return nil
	}
	if err := os.WriteFile(abspath, body, 0o644); err != nil {
		f.failRequired()
		eprintf("[-] %s/%s: failed to write to disk: %s\n", f.cfg.URL, path, err)
		return nil
	}

	// find refs
	var tasks []string
	for _, ref := range refRegex.FindAllString(string(body), -1) {
		if !strings.HasSuffix(ref, "*") && isSafePath(ref) {
			tasks = append(tasks, ".git/"+ref, ".git/logs/"+ref)
		}
	}
	return tasks
}

// findObjectsTask downloads an object file and returns the SHA1s it
// references (FindObjectsWorker).
func (f *fetcher) findObjectsTask(obj string) []string {
	if !isSHA1(obj) {
		f.failRequired()
		eprintf("[-] %s: invalid object id %q\n", f.cfg.URL, obj)
		return nil
	}

	path := ".git/objects/" + obj[:2] + "/" + obj[2:]
	abspath, err := filepath.Abs(filepath.Join(f.cfg.Directory, path))
	if err != nil {
		f.failRequired()
		eprintf("[-] %s/%s: failed to resolve destination: %s\n", f.cfg.URL, path, err)
		return nil
	}

	if fileExists(abspath) {
		printf("[=] Already downloaded %s/%s\n", f.cfg.URL, path)
	} else {
		resp, err := f.request(path)
		if err != nil {
			f.failRequired()
			eprintf("[-] %s/%s: request failed: %s\n", f.cfg.URL, path, err)
			return nil
		}
		defer resp.Body.Close()

		printf("[*] Fetching %s/%s [%d]\n", f.cfg.URL, path, resp.StatusCode)

		if valid, reason := verifyResponse(resp, f.cfg.AnyStatus); !valid {
			f.failRequired()
			f.reject(resp, path, reason)
			return nil
		}

		if err := f.writeResponse(resp, path); err != nil {
			f.failRequired()
			eprintf("[-] %s/%s: failed to write to disk: %s\n", f.cfg.URL, path, err)
			return nil
		}
	}

	// parse object file to find other objects
	refs, err := getReferencedSHA1(abspath)
	if err != nil {
		f.failRequired()
		eprintf("[-] %s: cannot parse object file: %s\n", abspath, err)
		return nil
	}
	return refs
}
