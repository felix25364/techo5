package streaming

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"os"
	"path/filepath"
	"testing"
)

func TestSoloistDownloadExtractsOnlyAnARMExecutable(t *testing.T) {
	// Minimal 32-bit, little-endian ARM executable ELF header. The installer
	// also queries the version on the target architecture before activating it.
	binary := make([]byte, 52)
	copy(binary, []byte{0x7f, 'E', 'L', 'F', 1, 1, 1})
	binary[16], binary[18], binary[20], binary[40] = 2, 40, 1, 52
	type member struct {
		name string
		data []byte
		flag byte
	}
	executable := member{"./soloist", binary, tar.TypeReg}
	wrongArchitecture := bytes.Clone(binary)
	wrongArchitecture[18] = 62 // EM_X86_64
	for _, tt := range []struct {
		name               string
		files              []member
		corrupt, wantError bool
	}{
		{name: "accept only the expected member", files: []member{{"../../outside", []byte("ignore"), tar.TypeReg}, executable}},
		{name: "duplicate", files: []member{executable, executable}, wantError: true},
		{name: "link", files: []member{{"soloist", nil, tar.TypeSymlink}}, wantError: true},
		{name: "wrong architecture", files: []member{{"soloist", wrongArchitecture, tar.TypeReg}}, wantError: true},
		{name: "bad checksum", files: []member{executable}, corrupt: true, wantError: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			var archive bytes.Buffer
			zip := gzip.NewWriter(&archive)
			writer := tar.NewWriter(zip)
			for _, file := range tt.files {
				h := &tar.Header{Name: file.name, Size: int64(len(file.data)), Typeflag: file.flag}
				if file.flag == tar.TypeSymlink {
					h.Linkname = "/outside"
				}
				if err := writer.WriteHeader(h); err != nil {
					t.Fatal(err)
				}
				if _, err := writer.Write(file.data); err != nil {
					t.Fatal(err)
				}
			}
			if err := writer.Close(); err != nil {
				t.Fatal(err)
			}
			if err := zip.Close(); err != nil {
				t.Fatal(err)
			}
			if tt.corrupt {
				archive.Bytes()[archive.Len()-8] ^= 0xff
			}
			dir := t.TempDir()
			target := filepath.Join(dir, "soloist")
			err := extractSoloistBinary(&archive, target)
			if (err != nil) != tt.wantError {
				t.Fatalf("unexpected result: %v", err)
			}
			if err == nil {
				data, readErr := os.ReadFile(target)
				if readErr != nil || !bytes.Equal(data, binary) {
					t.Fatalf("extracted the wrong file: %v", readErr)
				}
				entries, err := os.ReadDir(dir)
				if err != nil || len(entries) != 1 {
					t.Fatal("the runtime archive wrote extra files")
				}
			}
		})
	}
}
