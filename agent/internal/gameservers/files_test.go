package gameservers

import (
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestWriteFromChownsAfterProduce(t *testing.T) {
	dir := t.TempDir()
	ifs, err := openInstanceFS(dir, 1234, 5678)
	if err != nil {
		t.Fatal(err)
	}
	defer ifs.Close()

	var events []string
	var modeDuringProduce, modeAtChown os.FileMode
	var gotUID, gotGID int
	ifs.chown = func(fh *os.File, uid, gid int) error {
		st, err := fh.Stat()
		if err != nil {
			t.Fatalf("stat at chown: %v", err)
		}
		modeAtChown = st.Mode().Perm()
		gotUID, gotGID = uid, gid
		events = append(events, "chown")
		return nil
	}

	err = ifs.writeFrom("server.jar", func(w io.Writer) error {
		events = append(events, "produce")
		fh := w.(*os.File)
		st, err := fh.Stat()
		if err != nil {
			return err
		}
		modeDuringProduce = st.Mode().Perm()
		_, err = w.Write([]byte("verified-jar"))
		return err
	})
	if err != nil {
		t.Fatalf("writeFrom: %v", err)
	}
	if strings.Join(events, ",") != "produce,chown" {
		t.Fatalf("events = %v, want [produce chown]", events)
	}
	if modeDuringProduce != 0o600 {
		t.Fatalf("mode during produce = %04o, want 0600", modeDuringProduce)
	}
	if modeAtChown != 0o640 || gotUID != 1234 || gotGID != 5678 {
		t.Fatalf("at chown: mode=%04o uid=%d gid=%d", modeAtChown, gotUID, gotGID)
	}
	got, err := os.ReadFile(filepath.Join(dir, "server.jar"))
	if err != nil || string(got) != "verified-jar" {
		t.Fatalf("target file = %q, %v", got, err)
	}
}

func TestWriteFromFailedProduceNeverChowns(t *testing.T) {
	dir := t.TempDir()
	target := filepath.Join(dir, "server.jar")
	if err := os.WriteFile(target, []byte("old"), 0o640); err != nil {
		t.Fatal(err)
	}
	ifs, err := openInstanceFS(dir, 1234, 5678)
	if err != nil {
		t.Fatal(err)
	}
	defer ifs.Close()

	chownCalls := 0
	ifs.chown = func(*os.File, int, int) error {
		chownCalls++
		return nil
	}
	err = ifs.writeFrom("server.jar", func(w io.Writer) error {
		_, _ = w.Write([]byte("tampered"))
		return errors.New("SHA-1 mismatch")
	})
	if err == nil || !strings.Contains(err.Error(), "SHA-1 mismatch") {
		t.Fatalf("writeFrom err = %v", err)
	}
	if chownCalls != 0 {
		t.Fatalf("chown called %d times on failed produce", chownCalls)
	}
	got, _ := os.ReadFile(target)
	if string(got) != "old" {
		t.Fatalf("target changed to %q", got)
	}
	entries, _ := os.ReadDir(dir)
	for _, e := range entries {
		if strings.HasPrefix(e.Name(), ".zd-tmp-") {
			t.Fatalf("leftover temp file %q", e.Name())
		}
	}
}
