package main

// The .asamirror file:
//
//	ASAMIRROR1\n
//	<len>\n<manifest JSON>      plain, so a file can be identified without its password
//	<len>\n<key.age>            the project's age identity, encrypted with the owner's password (scrypt)
//	<age stream to EOF>         zstd(tar(image.tar, db.dump, config/*, data/*)), encrypted to the project key
//
// Format 2 splits the program from the data: images are ~99% of the bytes and change only
// on a deploy. <site>-app-<key>.asamirror (Part "app") holds image.tar and is written once
// per set of images; the nightly <site>-<day>.asamirror names it in App and holds the rest.
// Both are encrypted to the same project key, so one password opens both.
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
	"path/filepath"
	"regexp"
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
	Images     []string    `json:"images,omitempty"` // format 2: the image names the project runs
	App        string      `json:"app,omitempty"`    // format 2 nightly: its program file
	Part       string      `json:"part,omitempty"`   // "app": this is a program file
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

// backupParts: a backup sent in pieces (Telegram takes 50 MB per file) is
// x.asamirror.001, .002, ... and is read as one stream; any other path is one file.
func backupParts(path string) ([]string, int64, error) {
	base, split := strings.CutSuffix(path, ".001")
	ps := []string{path}
	if split {
		for i := 2; ; i++ {
			p := fmt.Sprintf("%s.%03d", base, i)
			if _, err := os.Stat(p); err != nil {
				break
			}
			ps = append(ps, p)
		}
		if all, _ := filepath.Glob(base + ".[0-9][0-9][0-9]"); len(all) > len(ps) {
			return nil, 0, fmt.Errorf("%s: part %03d is missing (%d of %d parts here)", filepath.Base(base), len(ps)+1, len(ps), len(all))
		}
	}
	var size int64
	for _, p := range ps {
		fi, err := os.Stat(p)
		if err != nil {
			return nil, 0, err
		}
		if !fi.Mode().IsRegular() {
			return nil, 0, fmt.Errorf("%s: not a file", p)
		}
		size += fi.Size()
	}
	return ps, size, nil
}

type multiFile []*os.File

func (m multiFile) Close() error {
	for _, f := range m {
		f.Close()
	}
	return nil
}

// openBackup reads the plain header and leaves the reader at the encrypted payload.
func openBackup(path string) (*Manifest, []byte, *bufio.Reader, io.Closer, error) {
	ps, _, err := backupParts(path)
	if err != nil {
		return nil, nil, nil, nil, err
	}
	var files multiFile
	var rs []io.Reader
	for _, p := range ps {
		f, err := os.Open(p)
		if err != nil {
			files.Close()
			return nil, nil, nil, nil, err
		}
		files = append(files, f)
		rs = append(rs, f)
	}
	f := files
	fail := func(e error) (*Manifest, []byte, *bufio.Reader, io.Closer, error) {
		f.Close()
		return nil, nil, nil, nil, fmt.Errorf("%s: not an asa-mirror backup (%v)", path, e)
	}
	r := bufio.NewReaderSize(io.MultiReader(rs...), 1<<20)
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
	if m.Format < 1 || m.Format > 2 || !validSite(m.Site) {
		return fail(fmt.Errorf("format %d / site %q not supported", m.Format, m.Site))
	}
	key, err := readBlock(r, 1<<16)
	if err != nil {
		return fail(err)
	}
	return &m, key, r, f, nil
}

// dayFile and appFile tell a project's nightly files from its program files
// (a project named "x-app" must not look like a program file of "x").
var (
	dayRe = regexp.MustCompile(`^(.+)-\d{4}-\d{2}-\d{2}\.asamirror$`)
	appRe = regexp.MustCompile(`^(.+)-app-[0-9a-f]{12}\.asamirror$`)
)

func isDayFile(site, name string) bool { m := dayRe.FindStringSubmatch(name); return m != nil && m[1] == site }
func isAppFile(site, name string) bool { m := appRe.FindStringSubmatch(name); return m != nil && m[1] == site }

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
