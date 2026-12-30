package streaming

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/tls"
	"crypto/x509"
	"debug/elf"
	"errors"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"github.com/HuskerMinion/techo5/echod/internal/lib/rootonly"
)

const soloistDownloadURL = "https://soloist-builds.spotifycdn.com/soloist_release_arm32.tar.gz"
const soloistSupportPath = "/usr/share/techo5/soloist-support-armhf.tar.gz"
const soloistDownloadMost = 48 << 20

// Optional open-source support files prepared by the ARMv7 release build.
// An image can also supply the same archive at soloistSupportPath.
var soloistSupportArchive []byte

var soloistVersionPattern = regexp.MustCompile(`\b[0-9]{1,6}(\.[0-9]{1,6}){2,3}\b`)

func installedSoloistVersion(base string) string {
	path := filepath.Join(base, "version")
	if !rootonly.File(path) {
		return ""
	}
	f, err := os.Open(path)
	if err != nil {
		return ""
	}
	defer f.Close()
	b, _ := io.ReadAll(io.LimitReader(f, 80))
	return soloistVersionPattern.FindString(string(b))
}

func (f *Feature) InstallSoloist(ctx context.Context) error {
	return f.withSoloistStopped(func() error { return installSoloist(ctx) })
}

func installSoloist(ctx context.Context) error {
	base := soloistDir()
	if !rootonly.MkdirAll(base, 0o755) || !rootonly.MkdirAll(runDir, 0o755) {
		return errors.New("the private Soloist runtime directories are unavailable")
	}
	cred := receiverCred()
	if cred == nil {
		return errors.New("Soloist requires the streaming user")
	}
	dir, err := os.MkdirTemp(runDir, "soloist-")
	if err != nil {
		return errors.New("could not prepare the Soloist runtime in RAM")
	}
	defer os.RemoveAll(dir)
	runtimeDir := filepath.Join(dir, "runtime")
	if err := os.Mkdir(runtimeDir, 0o755); err != nil {
		return err
	}
	archive := filepath.Join(base, "runtime.tar.gz")
	unpack := exec.CommandContext(ctx, "tar", "-xz", "-C", runtimeDir)
	switch {
	case rootonly.File(archive):
		unpack.Args = append(unpack.Args, "-f", archive)
	case rootonly.File(soloistSupportPath):
		unpack.Args = append(unpack.Args, "-f", soloistSupportPath)
	case len(soloistSupportArchive) > 0:
		unpack.Args = append(unpack.Args, "-f", "-")
		unpack.Stdin = bytes.NewReader(soloistSupportArchive)
	default:
		return errors.New("this build needs the TECHO5 ARMv7 Soloist support archive before it can install Soloist")
	}
	if err := unpack.Run(); err != nil {
		return errors.New("could not unpack the TECHO5 Soloist support runtime")
	}
	// The receiver needs to traverse the temporary directory to query its version.
	if err := os.Chmod(dir, 0o755); err != nil {
		return err
	}
	if err := downloadSoloist(ctx, filepath.Join(runtimeDir, "soloist")); err != nil {
		return err
	}
	rt := soloistRuntime{dir: runtimeDir, cred: cred, state: dir, session: dir}
	version, err := probeSoloistVersion(ctx, rt)
	if err != nil {
		return err
	}
	stage, err := os.CreateTemp(base, ".runtime-")
	if err != nil {
		return errors.New("could not stage the new Soloist runtime on persistent storage")
	}
	defer os.Remove(stage.Name())
	pack := exec.CommandContext(ctx, "tar", "-czf", "-", "-C", runtimeDir, "soloist", "bin", "lib", "config")
	pack.Stdout = stage
	packErr := pack.Run()
	syncErr := stage.Sync()
	closeErr := stage.Close()
	if packErr != nil || syncErr != nil || closeErr != nil {
		return errors.New("could not save the Soloist runtime; check free storage")
	}
	if err := os.Rename(stage.Name(), archive); err != nil {
		return errors.New("could not activate the new Soloist runtime")
	}
	_ = os.Remove(filepath.Join(base, "version"))
	_ = os.WriteFile(filepath.Join(base, "version"), []byte(version+"\n"), 0o644)
	return nil
}

type soloistVersionOutput struct{ buf bytes.Buffer }

func (w *soloistVersionOutput) Write(p []byte) (int, error) {
	_, _ = w.buf.Write(p[:min(len(p), 2048-w.buf.Len())])
	return len(p), nil
}

func probeSoloistVersion(ctx context.Context, rt soloistRuntime) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	var out soloistVersionOutput
	p := rt.program("soloist", "--version")
	p.privateOutput = &out
	if err := runProgram(ctx, p); err != nil {
		return "", errors.New("the downloaded Soloist binary could not run with the isolated ARMHF runtime")
	}
	version := soloistVersionPattern.FindString(out.buf.String())
	if version == "" {
		return "", errors.New("the Soloist runtime did not report its version")
	}
	return version, nil
}

func downloadSoloist(ctx context.Context, target string) error {
	// Use the image's public CA bundle, without the owner CA or a caller's
	// proxy. The archive is executable code from Spotify's pinned origin.
	pem, err := os.ReadFile("/etc/ssl/certs/ca-certificates.crt")
	if err != nil {
		return errors.New("the device's public certificate bundle is unavailable")
	}
	roots := x509.NewCertPool()
	if !roots.AppendCertsFromPEM(pem) {
		return errors.New("the device's public certificate bundle could not be read")
	}
	tr := &http.Transport{TLSClientConfig: &tls.Config{RootCAs: roots, MinVersion: tls.VersionTLS12}}
	defer tr.CloseIdleConnections()
	client := &http.Client{Transport: tr, CheckRedirect: func(req *http.Request, via []*http.Request) error {
		if req.URL.Scheme != "https" || req.URL.Host != "soloist-builds.spotifycdn.com" || len(via) > 3 {
			return errors.New("unexpected Soloist download redirect")
		}
		return nil
	}}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, soloistDownloadURL, nil)
	if err != nil {
		return err
	}
	resp, err := client.Do(req)
	if err != nil {
		return errors.New("could not reach Spotify's runtime download")
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK || resp.ContentLength > soloistDownloadMost {
		return errors.New("Spotify's runtime download was unavailable or too large")
	}
	return extractSoloistBinary(resp.Body, target)
}

// Extract just the official executable, without applying archive-controlled
// paths, links, owners, or permissions.
func extractSoloistBinary(input io.Reader, target string) error {
	compressed := &io.LimitedReader{R: input, N: soloistDownloadMost + 1}
	gz, err := gzip.NewReader(compressed)
	if err != nil {
		return errors.New("Spotify returned an invalid Soloist runtime archive")
	}
	defer gz.Close()
	uncompressed := &io.LimitedReader{R: gz, N: soloistDownloadMost + 1}
	reader := tar.NewReader(uncompressed)
	found := false
	for {
		h, err := reader.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return errors.New("Spotify returned an incomplete Soloist runtime archive")
		}
		if strings.TrimPrefix(h.Name, "./") != "soloist" {
			continue
		}
		if found || h.Typeflag != tar.TypeReg || h.Size <= 0 || h.Size > soloistDownloadMost {
			return errors.New("Spotify returned an invalid Soloist executable")
		}
		found = true
		if err := os.Remove(target); err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
		f, err := os.OpenFile(target, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o755)
		if err != nil {
			return err
		}
		_, copyErr := io.Copy(f, reader)
		closeErr := f.Close()
		if copyErr != nil || closeErr != nil {
			return errors.New("could not copy the Soloist executable")
		}
	}
	if !found {
		return errors.New("Spotify's runtime archive contains no Soloist executable")
	}
	// Check the gzip checksum, including any data after the tar terminator.
	if _, err := io.Copy(io.Discard, uncompressed); err != nil || uncompressed.N == 0 || compressed.N == 0 {
		return errors.New("Spotify's runtime archive failed its gzip integrity check")
	}
	f, err := elf.Open(target)
	if err != nil {
		return errors.New("the Soloist download is not an executable")
	}
	defer f.Close()
	if f.Class != elf.ELFCLASS32 || f.Machine != elf.EM_ARM || f.Data != elf.ELFDATA2LSB ||
		f.Type != elf.ET_EXEC && f.Type != elf.ET_DYN {
		return errors.New("Spotify's Soloist download is not for Linux ARMv7")
	}
	return nil
}
