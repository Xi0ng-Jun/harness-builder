package experiment

import (
	"archive/tar"
	"bytes"
	"context"
	"crypto/ed25519"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"

	"harness-builder/internal/examproto"
	"harness-builder/internal/project"
)

type examClient struct {
	conn         *examproto.Conn
	pub          ed25519.PublicKey
	fp           string
	domain       string
	sharedDocker bool
	auth         examproto.AuthOK
}

// readExamToken reads the grant token strictly for the exam host client.
// Never expose tokens or HB_EXAM_* variables to developer or solver children.
func readExamToken(cfg *project.Project) (string, error) {
	path := cfg.Exam.TokenFile
	if strings.HasPrefix(path, "~/") {
		if home, err := os.UserHomeDir(); err == nil {
			path = filepath.Join(home, path[2:])
		}
	}
	if !filepath.IsAbs(path) {
		path = filepath.Join(cfg.Root, path)
	}
	f, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if err != nil {
		return "", errors.New("EXAM_TOKEN_REQUIRED: cannot read exam token file")
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil || !info.Mode().IsRegular() || info.Size() > 4096 {
		return "", errors.New("EXAM_TOKEN_REQUIRED: invalid exam token file")
	}
	if info.Mode().Perm()&0o077 != 0 {
		return "", errors.New("EXAM_TOKEN_REQUIRED: exam token file must not be group or world readable (chmod 0600)")
	}
	raw, err := io.ReadAll(io.LimitReader(f, 4097))
	if err != nil {
		return "", errors.New("EXAM_TOKEN_REQUIRED: cannot read exam token file")
	}
	token := strings.TrimSpace(string(raw))
	if !examproto.ValidToken(token) {
		return "", errors.New("EXAM_TOKEN_REQUIRED: malformed exam token")
	}
	return token, nil
}

func dialExamClient(ctx context.Context, cfg *project.Project) (*examClient, error) {
	if !cfg.RemoteExam() {
		return nil, errors.New("Blind exams require an isolated backend; trusted-native cannot run exams.")
	}
	backend, err := examproto.ParseBackend(cfg.Exam.Backend)
	if err != nil {
		return nil, err
	}
	token, err := readExamToken(cfg)
	if err != nil {
		return nil, err
	}
	rw, err := backend.Dial(ctx, os.Stderr)
	if err != nil {
		return nil, fmt.Errorf("connect exam backend: %w", err)
	}
	conn := examproto.NewConn(rw)
	ok := false
	defer func() {
		if !ok {
			conn.Close()
		}
	}()
	cn, err := examproto.NewNonce()
	if err != nil {
		return nil, err
	}
	reqProto := ""
	if cfg.IsBenchmark() {
		reqProto = examproto.ExamProtocolBenchmarkV1
	}
	var hello examproto.HelloOK
	if err := conn.Call(ctx, examproto.TypeHello, examproto.HelloRequest{
		ClientNonce:  cn,
		ExamProtocol: reqProto,
	}, &hello); err != nil {
		return nil, err
	}
	pub, err := examproto.VerifyHello(hello, cn, cfg.Exam.ServerKey)
	if err != nil {
		return nil, err
	}
	if hello.ExamProtocol != reqProto {
		return nil, fmt.Errorf("EXAM_PROTOCOL_MISMATCH: client requires exam_protocol %q, server negotiated %q", reqProto, hello.ExamProtocol)
	}
	// Classify remoteness on the client as well (essential for ssh stdio).
	domain := hello.Domain.Kind
	if backend.Kind == "ssh" {
		domain = examproto.Classify(examproto.Identity{UID: hello.Domain.UID, Machine: hello.Domain.Machine}, examproto.LocalIdentity())
	} else {
		local := examproto.LocalIdentity()
		if hello.Domain.UID == local.UID && (hello.Domain.Machine == "" || local.Machine == "" || hello.Domain.Machine == local.Machine) {
			domain = examproto.DomainSameUserTest
		}
	}
	if domain == examproto.DomainSameUserTest && os.Getenv("HB_EXAM_SAME_USER_TEST") != "1" {
		return nil, errors.New("EXAM_NOT_ISOLATED: exam server runs under the same user; use a separate account or remote host (tests may set HB_EXAM_SAME_USER_TEST=1)")
	}
	sharedDocker, dockerDetail := DetectSharedPrivilegedDocker(domain, hello.Domain.UID)
	if sharedDocker && os.Getenv("HB_EXAM_SAME_USER_TEST") != "1" {
		return nil, fmt.Errorf("EXAM_NOT_ISOLATED: developer account shares a high-privilege Docker daemon (%s) able to read grading-side private files; blind = true is refused", dockerDetail)
	}
	mac, err := examproto.ClientMAC(token, cn, hello.ServerNonce)
	if err != nil {
		return nil, err
	}
	var auth examproto.AuthOK
	if err := conn.Call(ctx, examproto.TypeAuth, examproto.AuthRequest{Grant: cfg.Exam.Grant, MAC: mac}, &auth); err != nil {
		return nil, err
	}
	ok = true
	return &examClient{conn: conn, pub: pub, fp: cfg.Exam.ServerKey, domain: domain, sharedDocker: sharedDocker, auth: auth}, nil
}

func (c *examClient) close() { _ = c.conn.Close() }

func (c *examClient) uploadObject(ctx context.Context, hash, dir string) error {
	var put examproto.PutOK
	if err := c.conn.Call(ctx, examproto.TypePutBegin, examproto.PutBeginRequest{Hash: hash, Size: 0}, &put); err != nil {
		return err
	}
	if put.Present {
		return nil
	}
	archive, err := packObjectTar(dir)
	if err != nil {
		return err
	}
	if err := c.conn.Call(ctx, examproto.TypePutBegin, examproto.PutBeginRequest{Hash: hash, Size: int64(len(archive))}, &put); err != nil {
		return err
	}
	if put.Present {
		return nil
	}
	const chunkSize = 1 << 20
	for off := 0; off < len(archive); off += chunkSize {
		end := min(off+chunkSize, len(archive))
		if err := c.conn.Call(ctx, examproto.TypePutChunk, examproto.PutChunkRequest{
			Hash:   hash,
			Offset: int64(off),
			Data:   archive[off:end],
		}, &put); err != nil {
			return err
		}
		if put.Present {
			return nil
		}
	}
	return c.conn.Call(ctx, examproto.TypePutEnd, examproto.PutEndRequest{Hash: hash}, &put)
}

func packObjectTar(dir string) ([]byte, error) {
	real, err := filepath.EvalSymlinks(dir)
	if err != nil || real != filepath.Clean(dir) {
		return nil, errors.New("harness directory unavailable or linked")
	}
	var names []string
	err = filepath.WalkDir(real, func(path string, d fs.DirEntry, werr error) error {
		if werr != nil {
			return werr
		}
		if path == real {
			return nil
		}
		info, err := os.Lstat(path)
		if err != nil {
			return err
		}
		if !info.IsDir() && !info.Mode().IsRegular() {
			return errors.New("harness contains a symlink or special file")
		}
		rel, err := filepath.Rel(real, path)
		if err != nil || !filepath.IsLocal(rel) {
			return errors.New("invalid path in harness")
		}
		names = append(names, filepath.ToSlash(rel))
		return nil
	})
	if err != nil {
		return nil, err
	}
	slices.Sort(names)
	var buf bytes.Buffer
	tw := tar.NewWriter(&buf)
	for _, rel := range names {
		full := filepath.Join(real, filepath.FromSlash(rel))
		info, err := os.Lstat(full)
		if err != nil {
			return nil, err
		}
		hdr := &tar.Header{Name: rel}
		if info.IsDir() {
			hdr.Typeflag = tar.TypeDir
			hdr.Name += "/"
			hdr.Mode = 0o700
		} else {
			hdr.Typeflag = tar.TypeReg
			hdr.Size = info.Size()
			hdr.Mode = int64(0o600 | (info.Mode().Perm() & 0o100))
		}
		if err := tw.WriteHeader(hdr); err != nil {
			return nil, err
		}
		if info.IsDir() {
			continue
		}
		f, err := os.Open(full)
		if err != nil {
			return nil, err
		}
		_, err = io.Copy(tw, io.LimitReader(f, hdr.Size+1))
		cerr := f.Close()
		if err != nil || cerr != nil {
			return nil, errors.Join(err, cerr)
		}
	}
	if err := tw.Close(); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

func evaluateSharedPrivilegedDockerSocket(domain string, devUID, graderUID int, sockPath string, sockOwnerUID int, writable bool) (bool, string) {
	if domain != examproto.DomainSeparateUID || !writable {
		return false, ""
	}
	// A rootless Docker daemon owned strictly by the developer's own non-root UID
	// (distinct from root and distinct from the grader UID) cannot read 0700 grader files.
	if devUID != 0 && sockOwnerUID == devUID && sockOwnerUID != graderUID {
		return false, ""
	}
	return true, fmt.Sprintf("%s (owner uid %d writable by developer uid %d)", sockPath, sockOwnerUID, devUID)
}

// CheckSharedPrivilegedDockerForTest evaluates shared-Docker blind-isolation policy
// deterministically against an explicit developer/socket/grader UID configuration.
func CheckSharedPrivilegedDockerForTest(domain string, graderUID int, sockPath string, sockOwnerUID int, writable bool) (bool, string) {
	devUID := os.Geteuid()
	if sockOwnerUID != 0 && devUID == 0 {
		devUID = sockOwnerUID
	}
	return evaluateSharedPrivilegedDockerSocket(domain, devUID, graderUID, sockPath, sockOwnerUID, writable)
}

// DetectSharedPrivilegedDocker reports whether the developer process on a
// separate-uid local machine has write access to a rootful or grader-owned
// Docker daemon socket capable of reading grading-side private files.
func DetectSharedPrivilegedDocker(domain string, graderUID int) (bool, string) {
	if domain != examproto.DomainSeparateUID {
		return false, ""
	}
	candidates := []string{"/var/run/docker.sock", "/run/docker.sock"}
	if dh := strings.TrimSpace(os.Getenv("DOCKER_HOST")); strings.HasPrefix(dh, "unix://") {
		p := strings.TrimPrefix(dh, "unix://")
		if p != "" && !slices.Contains(candidates, p) {
			candidates = append([]string{p}, candidates...)
		}
	}
	devUID := os.Geteuid()
	for _, path := range candidates {
		info, err := os.Stat(path)
		if err != nil || info.Mode()&os.ModeSocket == 0 {
			continue
		}
		st, ok := info.Sys().(*syscall.Stat_t)
		if !ok {
			continue
		}
		writable := syscall.Access(path, 2) == nil // W_OK
		if shared, detail := evaluateSharedPrivilegedDockerSocket(domain, devUID, graderUID, path, int(st.Uid), writable); shared {
			return true, detail
		}
	}
	return false, ""
}
