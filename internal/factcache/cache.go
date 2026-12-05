//go:build go1.27

package factcache

import (
	"bufio"
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
)

type progReq struct {
	ID       int64  `json:"ID"`
	Command  string `json:"Command"`
	ActionID []byte `json:"ActionID,omitzero"`
	OutputID []byte `json:"OutputID,omitzero"`
	BodySize int64  `json:"BodySize,omitzero"`
}

type progResp struct {
	ID            int64    `json:"ID"`
	KnownCommands []string `json:"KnownCommands,omitzero"`
	Err           string   `json:"Err,omitzero"`
	Miss          bool     `json:"Miss,omitzero"`
	DiskPath      string   `json:"DiskPath,omitzero"`
}

type Store struct {
	mu      sync.Mutex
	dir     string
	cmd     *exec.Cmd
	stdin   io.WriteCloser
	stdout  *bufio.Reader
	nextID  atomic.Int64
	canGet  bool
	canPut  bool
	Hits    atomic.Int64
	Misses  atomic.Int64
	Backend string
}

func Open() (*Store, error) {
	gocacheOut, err := exec.Command("go", "env", "GOCACHE").Output()
	if err != nil {
		return nil, fmt.Errorf("go env GOCACHE: %w", err)
	}
	baseDir := filepath.Join(strings.TrimSpace(string(gocacheOut)), "gotia-go127-v1")
	if err := os.MkdirAll(baseDir, 0o755); err != nil {
		return nil, err
	}
	s := &Store{dir: baseDir, Backend: "disk"}

	if prog := strings.TrimSpace(os.Getenv("GOCACHEPROG")); prog != "" {
		if err := s.startProg(prog); err == nil {
			s.Backend = "gocacheprog:" + prog
		}
	}
	return s, nil
}

func (s *Store) startProg(prog string) error {
	fields := strings.Fields(prog)
	if len(fields) == 0 {
		return fmt.Errorf("empty GOCACHEPROG")
	}
	cmd := exec.Command(fields[0], fields[1:]...)
	cmd.Stderr = os.Stderr
	in, err := cmd.StdinPipe()
	if err != nil {
		return err
	}
	out, err := cmd.StdoutPipe()
	if err != nil {
		return err
	}
	if err := cmd.Start(); err != nil {
		return err
	}
	rd := bufio.NewReader(out)
	line, err := rd.ReadBytes('\n')
	if err != nil {
		_ = cmd.Process.Kill()
		return err
	}
	var capResp progResp
	if err := json.Unmarshal(line, &capResp); err != nil {
		_ = cmd.Process.Kill()
		return err
	}
	for _, c := range capResp.KnownCommands {
		switch c {
		case "get":
			s.canGet = true
		case "put":
			s.canPut = true
		}
	}
	s.cmd = cmd
	s.stdin = in
	s.stdout = rd
	return nil
}

func (s *Store) Get(actionKey [32]byte, dst any) (bool, error) {
	if s.cmd != nil && s.canGet {
		if data, hit, err := s.progGet(actionKey); err == nil && hit {
			s.Hits.Add(1)
			return true, json.Unmarshal(data, dst)
		}
	}
	p := filepath.Join(s.dir, hex.EncodeToString(actionKey[:])+".json")
	data, err := os.ReadFile(p)
	if err != nil {
		s.Misses.Add(1)
		return false, nil
	}
	s.Hits.Add(1)
	return true, json.Unmarshal(data, dst)
}

func (s *Store) Put(actionKey [32]byte, val any) error {
	data, err := json.Marshal(val, json.Deterministic(true))
	if err != nil {
		return err
	}
	if s.cmd != nil && s.canPut {
		_ = s.progPut(actionKey, data)
	}
	p := filepath.Join(s.dir, hex.EncodeToString(actionKey[:])+".json")
	tmp := p + ".tmp"
	if err := os.WriteFile(tmp, data, 0o644); err != nil {
		return err
	}
	return os.Rename(tmp, p)
}

func (s *Store) progGet(actionKey [32]byte) ([]byte, bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	req, err := json.Marshal(progReq{ID: s.nextID.Add(1), Command: "get", ActionID: actionKey[:]})
	if err != nil {
		return nil, false, err
	}
	if _, err := s.stdin.Write(append(req, '\n')); err != nil {
		return nil, false, err
	}
	line, err := s.stdout.ReadBytes('\n')
	if err != nil {
		return nil, false, err
	}
	var resp progResp
	if err := json.Unmarshal(line, &resp); err != nil || resp.Miss || resp.Err != "" || resp.DiskPath == "" {
		return nil, false, nil
	}
	b, err := os.ReadFile(resp.DiskPath)
	return b, err == nil, err
}

func (s *Store) progPut(actionKey [32]byte, body []byte) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	outSum := sha256.Sum256(body)
	var buf bytes.Buffer
	if err := json.MarshalWrite(&buf, progReq{
		ID:       s.nextID.Add(1),
		Command:  "put",
		ActionID: actionKey[:],
		OutputID: outSum[:],
		BodySize: int64(len(body)),
	}, jsontext.Multiline(false)); err != nil {
		return err
	}
	buf.WriteByte('\n')
	if len(body) > 0 {
		if err := json.MarshalWrite(&buf, body); err != nil {
			return err
		}
		buf.WriteByte('\n')
	}
	if _, err := s.stdin.Write(buf.Bytes()); err != nil {
		return err
	}
	_, err := s.stdout.ReadBytes('\n')
	return err
}

func (s *Store) Close() error {
	if s.cmd == nil {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	req, _ := json.Marshal(progReq{ID: s.nextID.Add(1), Command: "close"})
	_, _ = s.stdin.Write(append(req, '\n'))
	_ = s.stdin.Close()
	return s.cmd.Wait()
}
