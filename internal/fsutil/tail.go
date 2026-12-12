/**
 * Small filesystem helpers for reading jsonl session tails and first lines.
 */
package fsutil

import (
	"bytes"
	"io"
	"os"
	"slices"
	"strings"
)

// tailChunkBytes is the read size of ReadTailLinesUntil's backward scan.
const tailChunkBytes = 256 * 1024

// ReadTailLinesUntil reads path backwards and returns its trailing non-blank
// lines in file order, trimmed. Scanning visits lines newest first and stops
// at the first one for which stop reports true; that line and everything
// before it are excluded. maxBytes caps how much is read: when the cap cuts
// through a line, that partial line is dropped rather than returned.
//
// Unlike ReadLastNLines, the read is sized by content (a time cutoff, say)
// instead of a fixed byte budget, so a long transcript costs only its tail.
func ReadTailLinesUntil(path string, maxBytes int64, stop func(line string) bool) ([]string, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	st, err := f.Stat()
	if err != nil {
		return nil, err
	}

	pos := st.Size()
	budget := maxBytes
	// carry holds the head of the oldest region read so far: the tail end of
	// a line that starts in bytes not yet read.
	var carry []byte
	var newestFirst []string
	for pos > 0 && budget > 0 {
		n := min(int64(tailChunkBytes), pos, budget)
		pos -= n
		budget -= n
		chunk := make([]byte, n, n+int64(len(carry)))
		if _, err := f.ReadAt(chunk, pos); err != nil && err != io.EOF {
			return nil, err
		}
		data := append(chunk, carry...)

		// Before the start of the file, the first line in data may continue
		// further back: hold it until the preceding chunk completes it.
		start := 0
		if pos > 0 {
			cut := bytes.IndexByte(data, '\n')
			if cut < 0 {
				carry = data
				continue
			}
			carry = data[:cut]
			start = cut + 1
		} else {
			carry = nil
		}

		lines := bytes.Split(data[start:], []byte{'\n'})
		for i := len(lines) - 1; i >= 0; i-- {
			line := strings.TrimSpace(string(lines[i]))
			if line == "" {
				continue
			}
			if stop(line) {
				slices.Reverse(newestFirst)
				return newestFirst, nil
			}
			newestFirst = append(newestFirst, line)
		}
	}
	slices.Reverse(newestFirst)
	return newestFirst, nil
}

// ReadLastNLines reads up to maxBytes from the end of path and splits on newlines.
func ReadLastNLines(path string, maxBytes int) ([]string, error) {
	st, err := os.Stat(path)
	if err != nil {
		return nil, err
	}
	size := st.Size()
	start := size - int64(maxBytes)
	if start < 0 {
		start = 0
	}
	length := size - start
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	buf := make([]byte, length)
	if _, err := f.ReadAt(buf, start); err != nil && err != io.EOF {
		return nil, err
	}
	return splitLines(string(buf)), nil
}

// ReadFirstLine reads until the first newline (or maxBytes).
// session_meta can run tens to hundreds of KB, so a small fixed window would truncate JSON.
func ReadFirstLine(path string, maxBytes int) (string, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer f.Close()

	var chunks []byte
	buf := make([]byte, 64*1024)
	var offset int64
	for offset < int64(maxBytes) {
		toRead := int64(len(buf))
		if int64(maxBytes)-offset < toRead {
			toRead = int64(maxBytes) - offset
		}
		n, err := f.ReadAt(buf[:toRead], offset)
		if n > 0 {
			chunks = append(chunks, buf[:n]...)
			offset += int64(n)
			if i := indexByte(chunks, '\n'); i >= 0 {
				return string(chunks[:i]), nil
			}
		}
		if err == io.EOF || n == 0 {
			break
		}
		if err != nil {
			return "", err
		}
	}
	text := trimSpace(string(chunks))
	if text == "" {
		return "", os.ErrNotExist
	}
	return text, nil
}

func splitLines(s string) []string {
	if s == "" {
		return nil
	}
	var lines []string
	start := 0
	for i := 0; i < len(s); i++ {
		if s[i] == '\n' {
			lines = append(lines, s[start:i])
			start = i + 1
		}
	}
	if start <= len(s) {
		lines = append(lines, s[start:])
	}
	return lines
}

func indexByte(b []byte, c byte) int {
	for i, x := range b {
		if x == c {
			return i
		}
	}
	return -1
}

func trimSpace(s string) string {
	i, j := 0, len(s)
	for i < j && (s[i] == ' ' || s[i] == '\t' || s[i] == '\n' || s[i] == '\r') {
		i++
	}
	for j > i && (s[j-1] == ' ' || s[j-1] == '\t' || s[j-1] == '\n' || s[j-1] == '\r') {
		j--
	}
	return s[i:j]
}
