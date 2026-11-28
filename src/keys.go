package main

import (
	"bufio"
	"bytes"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"

	"filippo.io/age"
	"golang.org/x/term"
)

var errWrongPassword = errors.New("wrong password")

func sealIdentity(id *age.X25519Identity, pass string) ([]byte, error) {
	r, err := age.NewScryptRecipient(pass)
	if err != nil {
		return nil, err
	}
	var buf bytes.Buffer
	w, err := age.Encrypt(&buf, r)
	if err != nil {
		return nil, err
	}
	io.WriteString(w, id.String()+"\n")
	if err := w.Close(); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

func unlockIdentity(keyAge []byte, pass string) (*age.X25519Identity, error) {
	sid, err := age.NewScryptIdentity(pass)
	if err != nil {
		return nil, err
	}
	r, err := age.Decrypt(bytes.NewReader(keyAge), sid)
	if err != nil {
		return nil, errWrongPassword
	}
	b, err := io.ReadAll(r)
	if err != nil {
		return nil, err
	}
	return age.ParseX25519Identity(strings.TrimSpace(string(b)))
}

// readPassword prompts on a terminal (twice when confirm), else takes the first stdin line.
func readPassword(prompt string, confirm bool) (string, error) {
	fd := int(os.Stdin.Fd())
	if !term.IsTerminal(fd) {
		line, err := bufio.NewReader(os.Stdin).ReadString('\n')
		if err != nil && line == "" {
			return "", errors.New("no password on stdin")
		}
		return strings.TrimRight(line, "\r\n"), nil
	}
	fmt.Fprint(os.Stderr, prompt)
	a, err := term.ReadPassword(fd)
	fmt.Fprintln(os.Stderr)
	if err != nil || !confirm {
		return string(a), err
	}
	fmt.Fprint(os.Stderr, "again: ")
	b, err := term.ReadPassword(fd)
	fmt.Fprintln(os.Stderr)
	if err != nil {
		return "", err
	}
	if string(a) != string(b) {
		return "", errors.New("the two passwords differ")
	}
	return string(a), nil
}

// keygen: run once per project on the server. The server keeps only recipient.txt
// (public) and key.age (private key sealed with the password); the password itself
// is never stored. A new key keeps the old one as key.age.<time>, because backups
// made before it still need it.
func cmdKeygen(args []string) error {
	fs := flag.NewFlagSet("keygen", flag.ExitOnError)
	dir := fs.String("dir", "", "key directory, e.g. /srv/backups/mirror/<site>")
	fs.Parse(args)
	if *dir == "" {
		return errors.New("usage: asa-mirror keygen -dir <dir>  (password on stdin or prompted)")
	}
	pass, err := readPassword("password for this project's mirror backups: ", true)
	if err != nil {
		return err
	}
	if len([]rune(pass)) < 12 {
		return errors.New("password must be at least 12 characters")
	}
	id, err := age.GenerateX25519Identity()
	if err != nil {
		return err
	}
	sealed, err := sealIdentity(id, pass)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(*dir, 0o700); err != nil {
		return err
	}
	stamp := time.Now().UTC().Format("20060102T150405Z")
	for _, n := range []string{"key.age", "recipient.txt"} {
		p := filepath.Join(*dir, n)
		if _, err := os.Stat(p); err == nil {
			if err := os.Rename(p, p+"."+stamp); err != nil {
				return err
			}
		}
	}
	if err := writeFileAtomic(filepath.Join(*dir, "key.age"), sealed, 0o600); err != nil {
		return err
	}
	if err := writeFileAtomic(filepath.Join(*dir, "recipient.txt"), []byte(id.Recipient().String()+"\n"), 0o644); err != nil {
		return err
	}
	fmt.Println("key ready:", id.Recipient().String())
	return nil
}

func writeFileAtomic(p string, b []byte, mode os.FileMode) error {
	tmp := p + ".tmp"
	if err := os.WriteFile(tmp, b, mode); err != nil {
		return err
	}
	return os.Rename(tmp, p)
}
