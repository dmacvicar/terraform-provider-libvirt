package provider

import (
	"bufio"
	"bytes"
	"context"
	"fmt"
	"io"
	"net/http"
	"os"
	"strings"

	"github.com/hashicorp/terraform-plugin-log/tflog"
)

// URLStream represents a stream from a URL with its optional size.
type URLStream struct {
	Reader io.ReadCloser
	Size   *int64
}

// isQcow2 looks at the first bytes of the stream, without consuming them.
func (s *URLStream) isQcow2() (bool, error) {
	buffered := bufio.NewReader(s.Reader)
	start, err := buffered.Peek(4)
	s.Reader = struct {
		io.Reader
		io.Closer
	}{buffered, s.Reader}
	if err != nil && err != io.EOF {
		return false, fmt.Errorf("could not read the content to upload: %w", err)
	}
	return bytes.Equal(start, []byte("QFI\xfb")), nil
}

// OpenURLStream opens a URL for reading and returns the stream with its size.
// Supports:
// - https:// URLs
// - file:// URLs
// - Plain absolute paths (treated as local files)
func OpenURLStream(ctx context.Context, url string) (*URLStream, error) {
	if strings.HasPrefix(url, "https://") || strings.HasPrefix(url, "http://") {
		return openHTTPStream(ctx, url)
	}

	// Handle file:// URLs and plain paths
	path := url
	if strings.HasPrefix(url, "file://") {
		path = strings.TrimPrefix(url, "file://")
	}

	return openFileStream(ctx, path)
}

// openHTTPStream opens an HTTP(S) URL and returns a stream
func openHTTPStream(ctx context.Context, url string) (*URLStream, error) {
	tflog.Debug(ctx, "Opening HTTP stream", map[string]any{"url": url})

	req, err := http.NewRequestWithContext(ctx, "GET", url, nil)
	if err != nil {
		return nil, fmt.Errorf("failed to create HTTP request: %w", err)
	}

	client := &http.Client{}
	resp, err := client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("failed to fetch URL: %w", err)
	}

	if resp.StatusCode != http.StatusOK {
		_ = resp.Body.Close()
		return nil, fmt.Errorf("HTTP request failed with status %d: %s", resp.StatusCode, resp.Status)
	}

	var size *int64
	if resp.ContentLength >= 0 {
		contentLength := resp.ContentLength
		size = &contentLength
	}

	logFields := map[string]any{"url": url}
	if size != nil {
		logFields["size"] = *size
	}

	tflog.Debug(ctx, "HTTP stream opened", logFields)

	return &URLStream{
		Reader: resp.Body,
		Size:   size,
	}, nil
}

// openFileStream opens a local file and returns a stream
func openFileStream(ctx context.Context, path string) (*URLStream, error) {
	tflog.Debug(ctx, "Opening file stream", map[string]any{"path": path})

	// Get file size
	stat, err := os.Stat(path)
	if err != nil {
		return nil, fmt.Errorf("failed to stat file: %w", err)
	}

	if stat.IsDir() {
		return nil, fmt.Errorf("path is a directory, not a file: %s", path)
	}

	// Open file
	file, err := os.Open(path)
	if err != nil {
		return nil, fmt.Errorf("failed to open file: %w", err)
	}

	tflog.Debug(ctx, "File stream opened", map[string]any{
		"path": path,
		"size": stat.Size(),
	})

	size := stat.Size()

	return &URLStream{
		Reader: file,
		Size:   &size,
	}, nil
}
