package main

import (
	"fmt"
	"io"
	"os"
)

func readRegularFileLimited(path string, maxBytes int64) ([]byte, error) {
	f, _, err := openRegularFileLimited(path, maxBytes, os.Open)
	if err != nil {
		return nil, err
	}
	defer f.Close()

	data, err := io.ReadAll(io.LimitReader(f, maxBytes+1))
	if err != nil {
		return nil, err
	}
	if int64(len(data)) > maxBytes {
		return nil, fmt.Errorf("file too large; maximum size is %d bytes", maxBytes)
	}
	return data, nil
}

// openRegularFileLimited opens a regular file of at most maxBytes. It is checked
// before it is opened, since opening a pipe would wait for its writer, and again
// on the handle, which is the file whatever the path names by then.
func openRegularFileLimited(path string, maxBytes int64, open func(string) (*os.File, error)) (*os.File, os.FileInfo, error) {
	info, err := os.Stat(path)
	if err != nil {
		return nil, nil, err
	}
	if err := checkRegularFileLimited(path, info, maxBytes); err != nil {
		return nil, nil, err
	}

	f, err := open(path)
	if err != nil {
		return nil, nil, err
	}
	info, err = f.Stat()
	if err == nil {
		err = checkRegularFileLimited(path, info, maxBytes)
	}
	if err != nil {
		_ = f.Close()
		return nil, nil, err
	}
	return f, info, nil
}

func checkRegularFileLimited(path string, info os.FileInfo, maxBytes int64) error {
	if !info.Mode().IsRegular() {
		return fmt.Errorf("%s is not a regular file", path)
	}
	if info.Size() > maxBytes {
		return fmt.Errorf("file too large (%d bytes); maximum size is %d bytes", info.Size(), maxBytes)
	}
	return nil
}
