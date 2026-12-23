package s3

import (
	"bytes"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"sync"
	"sync/atomic"
)

// spillSize is the size above which a piece becomes a file.
const spillSize = 1 << 20

// piece is a run of bytes that nobody changes once it is written. Its file is deleted when the last
// holder lets go of it.
type piece struct {
	memory  []byte
	path    string
	size    int64
	holders atomic.Int64
}

// content is the body of an object. A copy of the object shares its pieces.
type content []*piece

func (c content) hold() {
	for _, one := range c {
		one.holders.Add(1)
	}
}

func (c content) release() {
	for _, one := range c {
		if one.holders.Add(-1) == 0 && one.path != "" {
			os.Remove(one.path)
		}
	}
}

// send writes a part of the content.
func (c content) send(to io.Writer, from, length int64) error {
	for _, one := range c {
		if from >= one.size {
			from -= one.size
			continue
		}
		part := min(length, one.size-from)
		if part == 0 {
			break
		}
		if err := one.send(to, from, part); err != nil {
			return err
		}
		from, length = 0, length-part
	}
	return nil
}

func (p *piece) send(to io.Writer, from, length int64) error {
	if p.path == "" {
		_, err := to.Write(p.memory[from : from+length])
		return err
	}
	file, err := os.Open(p.path)
	if err != nil {
		return err
	}
	defer file.Close()
	if _, err := file.Seek(from, io.SeekStart); err != nil {
		return err
	}
	_, err = io.CopyN(to, file, length)
	return err
}

// pieces creates the files of a run, in a folder of their own that appears with the first one.
type pieces struct {
	folder string
	mutex  sync.Mutex
	count  int
	closed bool
}

func (p *pieces) close() {
	p.mutex.Lock()
	defer p.mutex.Unlock()
	p.closed = true
}

func (p *pieces) create() (*os.File, error) {
	p.mutex.Lock()
	defer p.mutex.Unlock()
	if p.closed {
		return nil, errors.New("the server is closed")
	}
	if p.count == 0 {
		if err := os.Mkdir(p.folder, 0o700); err != nil {
			return nil, err
		}
	}
	p.count++
	return os.OpenFile(filepath.Join(p.folder, strconv.Itoa(p.count)), os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
}

// pieceWriter collects a new piece. Discard deletes it, unless finish has returned it before.
type pieceWriter struct {
	pieces *pieces
	memory bytes.Buffer
	file   *os.File
	size   int64
}

func (w *pieceWriter) Write(b []byte) (int, error) {
	w.size += int64(len(b))
	if w.file != nil {
		return w.file.Write(b)
	}
	if w.size <= spillSize {
		return w.memory.Write(b)
	}
	file, err := w.pieces.create()
	if err != nil {
		return 0, err
	}
	w.file = file
	if _, err := file.Write(w.memory.Bytes()); err != nil {
		return 0, err
	}
	w.memory = bytes.Buffer{}
	return file.Write(b)
}

// finish returns what was written, held once.
func (w *pieceWriter) finish() (content, error) {
	if w.size == 0 {
		return nil, nil
	}
	written := &piece{size: w.size}
	written.holders.Add(1)
	if w.file == nil {
		// The buffer has room to grow, which would stay with the object.
		written.memory = bytes.Clone(w.memory.Bytes())
		return content{written}, nil
	}
	written.path = w.file.Name()
	err := w.file.Close()
	w.file = nil
	if err != nil {
		os.Remove(written.path)
		return nil, err
	}
	return content{written}, nil
}

func (w *pieceWriter) discard() {
	if w.file != nil {
		w.file.Close()
		os.Remove(w.file.Name())
	}
}
