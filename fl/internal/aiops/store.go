package aiops

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
)

// Store 把事件存成一份 JSON + 一份 Markdown。
//
// 为什么不用 CRD/ConfigMap：
//   - 证据里有日志，单个对象可能几十 KB；事件是 append-only 的运营记录，
//     不是需要 informer 缓存的期望状态；
//   - 文件存储让 dashboard 可以脱离 API Server 查看历史报告，
//     也方便直接把 .md 作为交付物下载；
//   - 如果将来要集群化，只要替换这个 Store 接口为 ConfigMap/对象存储即可。
type Store struct {
	dir string
	mu  sync.Mutex
}

func DefaultDataDir() string {
	home, err := os.UserHomeDir()
	if err != nil || home == "" {
		return filepath.Join(".", "data", "aiops")
	}
	return filepath.Join(home, ".faultlab", "aiops")
}

func NewStore(dir string) (*Store, error) {
	if strings.TrimSpace(dir) == "" {
		dir = DefaultDataDir()
	}
	abs, err := filepath.Abs(dir)
	if err != nil {
		return nil, err
	}
	if err := os.MkdirAll(abs, 0o700); err != nil {
		return nil, fmt.Errorf("创建 AIOps 数据目录失败: %w", err)
	}
	return &Store{dir: abs}, nil
}

func (s *Store) Dir() string { return s.dir }

func (s *Store) Save(inc *Incident) error {
	if inc == nil || !validID(inc.ID) {
		return fmt.Errorf("非法事件 ID")
	}
	return s.saveLocked(inc)
}

func (s *Store) saveLocked(inc *Incident) error {
	raw, err := json.MarshalIndent(inc, "", "  ")
	if err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := writeAtomic(filepath.Join(s.dir, inc.ID+".json"), raw); err != nil {
		return err
	}
	if inc.Report != "" {
		if err := writeAtomic(filepath.Join(s.dir, inc.ID+".md"), []byte(inc.Report)); err != nil {
			return err
		}
	}
	return nil
}

func (s *Store) Load(id string) (*Incident, error) {
	if !validID(id) {
		return nil, fmt.Errorf("非法事件 ID")
	}
	raw, err := os.ReadFile(filepath.Join(s.dir, id+".json"))
	if err != nil {
		return nil, err
	}
	var inc Incident
	if err := json.Unmarshal(raw, &inc); err != nil {
		return nil, err
	}
	return &inc, nil
}

// LoadAll 读取所有事件；坏文件不会阻塞其他事件，返回的 errors 由 engine 记录。
func (s *Store) LoadAll() ([]*Incident, []error) {
	paths, err := filepath.Glob(filepath.Join(s.dir, "*.json"))
	if err != nil {
		return nil, []error{err}
	}
	var out []*Incident
	var errs []error
	for _, p := range paths {
		if strings.Contains(filepath.Base(p), ".tmp-") {
			continue
		}
		raw, err := os.ReadFile(p)
		if err != nil {
			errs = append(errs, err)
			continue
		}
		var inc Incident
		if err := json.Unmarshal(raw, &inc); err != nil {
			errs = append(errs, fmt.Errorf("%s: %w", filepath.Base(p), err))
			continue
		}
		out = append(out, &inc)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].CreatedAt.After(out[j].CreatedAt) })
	return out, errs
}

func (s *Store) Report(id string) ([]byte, error) {
	if !validID(id) {
		return nil, fmt.Errorf("非法事件 ID")
	}
	return os.ReadFile(filepath.Join(s.dir, id+".md"))
}

// Prune 只清理已结束的事件，保留最近 keep 条；运行中的事件永远不删。
func (s *Store) Prune(keep int) {
	if keep <= 0 {
		keep = 200
	}
	all, _ := s.LoadAll()
	closed := make([]*Incident, 0, len(all))
	for _, inc := range all {
		if !inc.Status.IsOpen() {
			closed = append(closed, inc)
		}
	}
	sort.Slice(closed, func(i, j int) bool { return closed[i].UpdatedAt.After(closed[j].UpdatedAt) })
	for i := keep; i < len(closed); i++ {
		id := closed[i].ID
		if !validID(id) {
			continue
		}
		_ = os.Remove(filepath.Join(s.dir, id+".json"))
		_ = os.Remove(filepath.Join(s.dir, id+".md"))
	}
}

func writeAtomic(path string, data []byte) error {
	dir := filepath.Dir(path)
	tmp, err := os.CreateTemp(dir, ".tmp-*")
	if err != nil {
		return err
	}
	name := tmp.Name()
	defer func() {
		_ = os.Remove(name)
	}()
	if err := tmp.Chmod(0o600); err != nil {
		_ = tmp.Close()
		return err
	}
	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	return os.Rename(name, path)
}

func validID(id string) bool {
	if id == "" || len(id) > 96 || strings.Contains(id, "..") {
		return false
	}
	for _, r := range id {
		if (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || r == '-' || r == '_' || r == '.' {
			continue
		}
		return false
	}
	return true
}
