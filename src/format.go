package main

// The .asamirror file:
//
//	ASAMIRROR1\n
//	<len>\n<manifest JSON>      plain, so a file can be identified without its password
//	<len>\n<key.age>            the project's age identity, encrypted with the owner's password (scrypt)
//	<age stream to EOF>         zstd(tar(image.tar, db.dump, config/*, data/*)), encrypted to the project key
//
// No outer tar: every part can be written and read as one stream, without temp files.
// age authenticates every 64 KiB chunk and the end of the stream, so a corrupted or
// truncated file fails while it is read.

import (
	"bufio"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"strconv"
	"strings"
	"time"
)

const magic = "ASAMIRROR1\n"

type Manifest struct {
	Format     int         `json:"format"`
	Site       string      `json:"site"`
	Day        string      `json:"day"`
	Created    time.Time   `json:"created"`
	Commit     string      `json:"commit,omitempty"`
	Image      string      `json:"image"`
	Framework  string      `json:"framework,omitempty"`
	Port       int         `json:"port"`
	HealthPath string      `json:"healthPath,omitempty"`
	HealthHost string      `json:"healthHost,omitempty"`
	Domains    []string    `json:"domains,omitempty"`
	Storage    []string    `json:"storage,omitempty"`
	Tables     int         `json:"tables"`
	ImageBytes int64       `json:"imageBytes"`
	DumpBytes  int64       `json:"dumpBytes"`
	DataFiles  int         `json:"dataFiles"`
	DataBytes  int64       `json:"dataBytes"`
	Recipient  string      `json:"recipient"`
	Kind       string      `json:"kind,omitempty"`  // "" factory site, "system" containers
	Entry      string      `json:"entry,omitempty"` // system: the container users reach
	Containers int         `json:"containers,omitempty"`
	Telegram   *TGConf     `json:"telegram,omitempty"`
	Routes     []RouteSpec `json:"routes,omitempty"`
}

func writeBlock(w io.Writer, b []byte) error {
	if _, err := fmt.Fprintf(w, "%d\n", len(b)); err != nil {
		return err
	}
	_, err := w.Write(b)
	return err
}

func readBlock(r *bufio.Reader, max int) ([]byte, error) {
	line, err := r.ReadString('\n')
	if err != nil {
		return nil, err
	}
	n, err := strconv.Atoi(strings.TrimSpace(line))
	if err != nil || n < 0 || n > max {
		return nil, errors.New("bad block length")
	}
	b := make([]byte, n)
	_, err = io.ReadFull(r, b)
	return b, err
}

// openBackup reads the plain header and leaves the reader at the encrypted payload.
func openBackup(path string) (*Manifest, []byte, *bufio.Reader, *os.File, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, nil, nil, nil, err
	}
	fail := func(e error) (*Manifest, []byte, *bufio.Reader, *os.File, error) {
		f.Close()
		return nil, nil, nil, nil, fmt.Errorf("%s: not an asa-mirror backup (%v)", path, e)
	}
	r := bufio.NewReaderSize(f, 1<<20)
	head := make([]byte, len(magic))
	if _, err := io.ReadFull(r, head); err != nil || string(head) != magic {
		return fail(errors.New("wrong magic"))
	}
	mb, err := readBlock(r, 1<<20)
	if err != nil {
		return fail(err)
	}
	var m Manifest
	if err := json.Unmarshal(mb, &m); err != nil {
		return fail(err)
	}
	if m.Format != 1 || !validSite(m.Site) {
		return fail(fmt.Errorf("format %d / site %q not supported", m.Format, m.Site))
	}
	key, err := readBlock(r, 1<<16)
	if err != nil {
		return fail(err)
	}
	return &m, key, r, f, nil
}

func validSite(s string) bool {
	if s == "" || len(s) > 63 || s[0] == '-' {
		return false
	}
	for _, c := range s {
		if !(c >= 'a' && c <= 'z' || c >= '0' && c <= '9' || c == '-') {
			return false
		}
	}
	return true
}
