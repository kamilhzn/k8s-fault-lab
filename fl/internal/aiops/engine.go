package aiops

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net/url"
	"sort"
	"strings"
	"sync"
	"time"

	"k8s.io/client-go/kubernetes"
	ctrlclient "sigs.k8s.io/controller-runtime/pkg/client"
)

// ErrScanning 表示上一轮扫描还没结束；API 可以据此返回 409 而不是排队。
var ErrScanning = errors.New("AIOps 正在扫描")

// Config 是引擎启动参数。Kube 必填；CRD 为空时仍能监控 Pod/Node，
// 只是无法关联/停止 ResilienceTest。
type Config struct {
	Kube             kubernetes.Interface
	CRD              ctrlclient.Client
	Namespaces       []string
	Interval         time.Duration
	AutoRemediate    bool
	DataDir          string
	LLM              LLMConfig
	Context          string
	Logger           *log.Logger
	RestartThreshold int32
	ResolveAfter     time.Duration
	// ConfirmScans 是“连续命中几次才开事件”的确认窗口。
	// 默认 2：一次扫描的瞬时 NotReady 不会单独开事件；
	// 第二次仍异常时才进入证据采集/分析。
	ConfirmScans int
}

// Engine 是 AIOps 的进程内调度器：
//
//	定时 Detect → 新告警建 Incident → 异步采集/分析/报告 → 可选自动修复 → 验证恢复
//
// 它只跑在 dashboard 里，不注册 controller；即使 dashboard 挂了，
// 正在跑的 ResilienceTest 也不受影响。
type Engine struct {
	cfg      Config
	log      *log.Logger
	store    *Store
	detector *Detector
	evidence *EvidenceCollector
	executor *ActionExecutor
	llm      *LLMAnalyzer

	mu         sync.Mutex
	incidents  map[string]*Incident
	active     map[string]string // target key -> incident id
	pending    map[string]Alert  // target key -> 连续命中但尚未建事件的告警
	lastClosed map[string]time.Time
	scanning   bool
	lastScan   time.Time
	lastError  string
	startedAt  time.Time
	started    bool
	ctx        context.Context
	wg         sync.WaitGroup
}

func NewEngine(cfg Config) (*Engine, error) {
	if cfg.Kube == nil {
		return nil, fmt.Errorf("AIOps 需要 Kubernetes client")
	}
	if cfg.Interval <= 0 {
		cfg.Interval = 20 * time.Second
	}
	if cfg.ResolveAfter <= 0 {
		cfg.ResolveAfter = 2 * cfg.Interval
		if cfg.ResolveAfter < 30*time.Second {
			cfg.ResolveAfter = 30 * time.Second
		}
	}
	if cfg.RestartThreshold <= 0 {
		cfg.RestartThreshold = 5
	}
	if cfg.ConfirmScans <= 0 {
		cfg.ConfirmScans = 2
	}
	if cfg.LLM.Enabled() {
		// 必须在保存 cfg 之前补默认值。否则调用侧拿到的是 Timeout=0，
		// 只留 5 秒预算，真实模型（尤其是长证据包）会被误判为超时。
		cfg.LLM = cfg.LLM.withDefaults()
	}
	if cfg.Logger == nil {
		cfg.Logger = log.Default()
	}
	store, err := NewStore(cfg.DataDir)
	if err != nil {
		return nil, err
	}
	cfg.DataDir = store.Dir()
	e := &Engine{
		cfg:        cfg,
		log:        cfg.Logger,
		store:      store,
		detector:   NewDetector(cfg.Kube, cfg.CRD, cfg.Namespaces, cfg.RestartThreshold),
		evidence:   NewEvidenceCollector(cfg.Kube, cfg.CRD, cfg.Context),
		executor:   NewActionExecutor(cfg.Kube, cfg.CRD, cfg.Namespaces, cfg.Logger),
		incidents:  map[string]*Incident{},
		active:     map[string]string{},
		pending:    map[string]Alert{},
		lastClosed: map[string]time.Time{},
	}
	if cfg.LLM.Enabled() {
		e.llm = NewLLMAnalyzer(cfg.LLM)
	}
	loaded, errs := store.LoadAll()
	for _, err := range errs {
		e.log.Printf("加载事件文件失败: %v", err)
	}
	now := time.Now().UTC()
	for _, inc := range loaded {
		e.incidents[inc.ID] = inc
		if inc.Status.IsOpen() {
			e.active[inc.Key] = inc.ID
		} else if now.Sub(inc.UpdatedAt) < 5*time.Minute {
			e.lastClosed[inc.Key] = inc.UpdatedAt
		}
	}
	store.Prune(200)
	return e, nil
}

// Start 启动后台扫描循环。可重复调用，只有第一次生效。
func (e *Engine) Start(ctx context.Context) {
	e.mu.Lock()
	if e.started {
		e.mu.Unlock()
		return
	}
	e.started = true
	e.ctx = ctx
	e.startedAt = time.Now().UTC()
	e.mu.Unlock()

	e.wg.Add(1)
	go func() {
		defer e.wg.Done()
		select {
		case <-ctx.Done():
			return
		case <-time.After(3 * time.Second):
		}
		if err := e.Scan(ctx); err != nil && !errors.Is(err, ErrScanning) && !errors.Is(err, context.Canceled) {
			e.log.Printf("首轮扫描失败: %v", err)
		}
		ticker := time.NewTicker(e.cfg.Interval)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				if err := e.Scan(ctx); err != nil && !errors.Is(err, ErrScanning) && !errors.Is(err, context.Canceled) {
					e.log.Printf("扫描失败: %v", err)
				}
			}
		}
	}()
}

// Wait 只给测试/优雅退出用。
func (e *Engine) Wait() { e.wg.Wait() }

// Scan 立即跑一轮检测 + 对账。它不会等待分析/修复完成。
func (e *Engine) Scan(ctx context.Context) error {
	e.mu.Lock()
	if e.scanning {
		e.mu.Unlock()
		return ErrScanning
	}
	e.scanning = true
	e.mu.Unlock()
	defer func() {
		e.mu.Lock()
		e.scanning = false
		e.mu.Unlock()
	}()

	alerts, state, err := e.detector.Detect(ctx)
	now := time.Now().UTC()
	e.mu.Lock()
	e.lastScan = now
	if err != nil {
		e.lastError = err.Error()
		e.mu.Unlock()
		return err
	}
	e.lastError = ""
	byKey := make(map[string]Alert, len(alerts))
	for _, a := range alerts {
		byKey[a.Key] = a
	}

	// 先做恢复对账，再为新告警建事件。避免“已经恢复”的告警又开一条。
	for id, inc := range e.incidents {
		if !inc.Status.IsOpen() {
			continue
		}
		if a, ok := byKey[inc.Key]; ok {
			mergeAlert(inc, a)
			inc.MissedScans = 0
			inc.UpdatedAt = now
			if err := e.store.Save(inc); err != nil {
				e.log.Printf("保存事件 %s 失败: %v", id, err)
			}
			continue
		}
		switch inc.Status {
		case StatusCollecting, StatusAnalyzing, StatusRemediating, StatusVerifying:
			continue
		}
		inc.MissedScans++
		if inc.MissedScans >= 3 && now.Sub(inc.LastSeen) >= e.cfg.ResolveAfter {
			e.resolveLocked(inc, now, "连续扫描未再检测到异常")
		}
	}

	toProcess := make([]string, 0, len(alerts))
	seen := make(map[string]bool, len(alerts))
	for _, a := range alerts {
		seen[a.Key] = true
		if _, ok := e.active[a.Key]; ok {
			continue
		}
		if closedAt, ok := e.lastClosed[a.Key]; ok && now.Sub(closedAt) < 5*time.Minute {
			continue
		}
		p, ok := e.pending[a.Key]
		if ok {
			mergeAlertValue(&p, a)
		} else {
			if a.Count == 0 {
				a.Count = 1
			}
			p = a
		}
		e.pending[a.Key] = p
		if p.Count < e.cfg.ConfirmScans {
			continue
		}
		delete(e.pending, a.Key)

		inc := &Incident{
			ID:        e.newIDLocked(now),
			Key:       p.Key,
			Status:    StatusCollecting,
			Severity:  p.Severity,
			Target:    Target{Kind: p.TargetKind, Namespace: p.Namespace, Name: p.TargetName},
			Alerts:    []Alert{p},
			CreatedAt: now,
			UpdatedAt: now,
			FirstSeen: p.FirstSeen,
			LastSeen:  p.LastSeen,
		}
		e.incidents[inc.ID] = inc
		e.active[inc.Key] = inc.ID
		if err := e.store.Save(inc); err != nil {
			e.log.Printf("保存新事件 %s 失败: %v", inc.ID, err)
		}
		e.log.Printf("新事件 %s target=%s reason=%s severity=%s（连续 %d 次）",
			inc.ID, inc.Target.String(), p.Reason, p.Severity, p.Count)
		toProcess = append(toProcess, inc.ID)
	}
	for key := range e.pending {
		if !seen[key] {
			delete(e.pending, key)
		}
	}
	e.mu.Unlock()

	for _, id := range toProcess {
		e.wg.Add(1)
		go func(id string) {
			defer e.wg.Done()
			e.process(ctx, id, state)
		}(id)
	}
	return nil
}

func (e *Engine) process(ctx context.Context, id string, state *ClusterState) {
	inc := e.Get(id)
	if inc == nil {
		return
	}
	collectCtx, cancel := context.WithTimeout(ctx, 20*time.Second)
	ev, err := e.evidence.Collect(collectCtx, inc, state)
	cancel()
	if err != nil {
		e.update(id, func(i *Incident) {
			i.Status = StatusFailed
			i.AnalysisError = "证据采集失败: " + err.Error()
			i.Report = BuildReport(i)
		})
		e.log.Printf("事件 %s 证据采集失败: %v", id, err)
		return
	}
	e.update(id, func(i *Incident) {
		i.Evidence = ev
		i.Status = StatusAnalyzing
	})
	inc = e.Get(id)
	if inc == nil {
		return
	}
	diag, aerr := e.analyze(ctx, inc)
	normalizeDiagnosis(diag)
	e.update(id, func(i *Incident) {
		i.Diagnosis = diag
		i.Actions = diag.Actions
		i.Summary = diag.Summary
		i.RootCause = diag.RootCause
		i.Confidence = diag.Confidence
		i.AnalysisSource = diag.Source
		if aerr != nil {
			i.AnalysisError = aerr.Error()
		}
		if len(i.Actions) > 0 {
			i.Status = StatusAwaitingApproval
		} else {
			i.Status = StatusMonitoring
		}
		i.Report = BuildReport(i)
	})
	e.log.Printf("事件 %s 分析完成 source=%s actions=%d", id, diag.Source, len(diag.Actions))

	if e.cfg.AutoRemediate && len(diag.Actions) > 0 {
		all := true
		for i := range diag.Actions {
			if !e.executor.AutoEligible(inc, &diag.Actions[i]) {
				all = false
				break
			}
		}
		if all {
			ids := make([]string, 0, len(diag.Actions))
			for _, a := range diag.Actions {
				ids = append(ids, a.ID)
			}
			e.log.Printf("事件 %s 自动执行 %d 个低风险动作", id, len(ids))
			e.wg.Add(1)
			go func() {
				defer e.wg.Done()
				e.remediate(ctx, id, ids, true)
			}()
		}
	}
}

func (e *Engine) analyze(ctx context.Context, inc *Incident) (*Diagnosis, error) {
	if e.llm == nil {
		return FallbackDiagnosis(inc), nil
	}
	callCtx, cancel := context.WithTimeout(ctx, e.cfg.LLM.Timeout+5*time.Second)
	defer cancel()
	diag, err := e.llm.Analyze(callCtx, inc)
	if err != nil {
		e.log.Printf("事件 %s 模型分析失败，回退规则引擎: %v", inc.ID, err)
		d := FallbackDiagnosis(inc)
		return d, fmt.Errorf("模型分析失败，已回退规则引擎: %w", err)
	}
	return diag, nil
}

// Approve 人工批准并异步执行修复。ids 为空表示执行全部待确认动作。
func (e *Engine) Approve(id string, ids []string) (*Incident, error) {
	inc := e.Get(id)
	if inc == nil {
		return nil, fmt.Errorf("事件不存在")
	}
	if e.ctx == nil {
		return nil, fmt.Errorf("AIOps 引擎未启动")
	}
	if inc.Status != StatusAwaitingApproval && inc.Status != StatusMonitoring {
		return nil, fmt.Errorf("当前状态 %s 不允许执行修复", inc.Status)
	}
	chosen := make([]string, 0, len(ids))
	if len(ids) == 0 {
		for _, a := range inc.Actions {
			if a.Status == "" || a.Status == "proposed" || a.Status == "approved" {
				chosen = append(chosen, a.ID)
			}
		}
	} else {
		valid := map[string]bool{}
		for _, a := range inc.Actions {
			valid[a.ID] = true
		}
		for _, id := range ids {
			if !valid[id] {
				return nil, fmt.Errorf("动作 %s 不存在", id)
			}
			chosen = append(chosen, id)
		}
	}
	if len(chosen) == 0 {
		return nil, fmt.Errorf("没有可执行的动作")
	}
	e.update(id, func(i *Incident) {
		i.Status = StatusRemediating
		for index := range i.Actions {
			for _, aid := range chosen {
				if i.Actions[index].ID == aid {
					i.Actions[index].Status = "approved"
				}
			}
		}
	})
	e.wg.Add(1)
	go func() {
		defer e.wg.Done()
		e.remediate(e.ctx, id, chosen, false)
	}()
	return e.Get(id), nil
}

func (e *Engine) remediate(ctx context.Context, id string, ids []string, auto bool) {
	inc := e.Get(id)
	if inc == nil {
		return
	}
	e.update(id, func(i *Incident) { i.Status = StatusRemediating })
	for _, aid := range ids {
		action := findAction(inc, aid)
		if action == nil {
			continue
		}
		now := time.Now().UTC()
		e.update(id, func(i *Incident) {
			if a := findAction(i, aid); a != nil {
				a.Status = "running"
				a.StartedAt = &now
			}
		})
		actx, cancel := context.WithTimeout(ctx, 20*time.Second)
		result, err := e.executor.Execute(actx, inc, action)
		cancel()
		finish := time.Now().UTC()
		e.update(id, func(i *Incident) {
			if a := findAction(i, aid); a != nil {
				a.FinishedAt = &finish
				if err != nil {
					a.Status = "failed"
					a.Error = err.Error()
				} else {
					a.Status = "succeeded"
					a.Result = result
				}
			}
			i.Report = BuildReport(i)
		})
		if err != nil {
			e.log.Printf("事件 %s 动作 %s(%s) 失败: %v", id, aid, action.Tool, err)
		} else {
			e.log.Printf("事件 %s 动作 %s(%s) 成功: %s", id, aid, action.Tool, result)
		}
	}

	e.update(id, func(i *Incident) {
		i.Status = StatusVerifying
		i.Verification = "修复动作已执行，等待一个观察窗口后确认"
		i.Report = BuildReport(i)
	})

	select {
	case <-ctx.Done():
		return
	case <-time.After(8 * time.Second):
	}
	e.verify(ctx, id, auto)
}

func (e *Engine) verify(ctx context.Context, id string, auto bool) {
	inc := e.Get(id)
	if inc == nil {
		return
	}
	alerts, _, err := e.detector.Detect(ctx)
	now := time.Now().UTC()
	if err != nil {
		e.update(id, func(i *Incident) {
			i.Status = StatusMonitoring
			i.Verification = "验证扫描失败：" + err.Error()
			i.Report = BuildReport(i)
		})
		return
	}
	found := false
	for _, a := range alerts {
		if a.Key == inc.Key {
			found = true
			break
		}
	}
	if found {
		e.update(id, func(i *Incident) {
			i.Status = StatusMonitoring
			i.Verification = "修复已执行，但观察窗口内异常仍存在；需要人工继续排查"
			i.Report = BuildReport(i)
		})
		return
	}
	e.update(id, func(i *Incident) {
		i.Status = StatusResolved
		i.Verification = "观察窗口内未再检测到同类异常，服务已恢复"
		i.ResolvedAt = &now
		i.Report = BuildReport(i)
	})
	e.mu.Lock()
	e.lastClosed[inc.Key] = now
	delete(e.active, inc.Key)
	e.mu.Unlock()
	e.log.Printf("事件 %s 已恢复（auto=%t）", id, auto)
}

// Ignore 人工降噪。它不会删除证据/报告，只是把状态置为 ignored。
func (e *Engine) Ignore(id, reason string) (*Incident, error) {
	inc := e.Get(id)
	if inc == nil {
		return nil, fmt.Errorf("事件不存在")
	}
	now := time.Now().UTC()
	e.update(id, func(i *Incident) {
		i.Status = StatusIgnored
		i.IgnoredReason = strings.TrimSpace(reason)
		i.UpdatedAt = now
		i.Report = BuildReport(i)
	})
	e.mu.Lock()
	delete(e.active, inc.Key)
	e.lastClosed[inc.Key] = now
	e.mu.Unlock()
	return e.Get(id), nil
}

// Reanalyze 用最新证据重跑分析。旧的动作历史会被替换；报告会重新生成。
func (e *Engine) Reanalyze(id string) (*Incident, error) {
	inc := e.Get(id)
	if inc == nil {
		return nil, fmt.Errorf("事件不存在")
	}
	if e.ctx == nil {
		return nil, fmt.Errorf("AIOps 引擎未启动")
	}
	e.update(id, func(i *Incident) {
		i.Status = StatusAnalyzing
		i.AnalysisError = ""
	})
	e.wg.Add(1)
	go func() {
		defer e.wg.Done()
		e.reanalyze(e.ctx, id)
	}()
	return e.Get(id), nil
}

func (e *Engine) reanalyze(ctx context.Context, id string) {
	inc := e.Get(id)
	if inc == nil {
		return
	}
	collectCtx, cancel := context.WithTimeout(ctx, 20*time.Second)
	ev, err := e.evidence.Collect(collectCtx, inc, nil)
	cancel()
	if err != nil {
		e.update(id, func(i *Incident) {
			i.Status = StatusFailed
			i.AnalysisError = "证据采集失败: " + err.Error()
			i.Report = BuildReport(i)
		})
		return
	}
	e.update(id, func(i *Incident) { i.Evidence = ev })
	inc = e.Get(id)
	diag, aerr := e.analyze(ctx, inc)
	normalizeDiagnosis(diag)
	e.update(id, func(i *Incident) {
		i.Diagnosis = diag
		i.Actions = diag.Actions
		i.Summary = diag.Summary
		i.RootCause = diag.RootCause
		i.Confidence = diag.Confidence
		i.AnalysisSource = diag.Source
		i.AnalysisError = ""
		if aerr != nil {
			i.AnalysisError = aerr.Error()
		}
		if len(i.Actions) > 0 {
			i.Status = StatusAwaitingApproval
		} else {
			i.Status = StatusMonitoring
		}
		i.Report = BuildReport(i)
	})
}

func (e *Engine) Get(id string) *Incident {
	e.mu.Lock()
	defer e.mu.Unlock()
	inc := e.incidents[id]
	if inc == nil {
		return nil
	}
	return cloneIncident(inc)
}

func (e *Engine) List() []IncidentSummary {
	e.mu.Lock()
	defer e.mu.Unlock()
	out := make([]IncidentSummary, 0, len(e.incidents))
	for _, inc := range e.incidents {
		pending := 0
		for _, a := range inc.Actions {
			if a.Status == "" || a.Status == "proposed" || a.Status == "approved" {
				pending++
			}
		}
		out = append(out, IncidentSummary{
			ID:             inc.ID,
			Key:            inc.Key,
			Status:         inc.Status,
			Severity:       inc.Severity,
			Target:         inc.Target,
			Summary:        inc.Summary,
			RootCause:      inc.RootCause,
			Confidence:     inc.Confidence,
			AnalysisSource: inc.AnalysisSource,
			AlertCount:     len(inc.Alerts),
			ActionCount:    len(inc.Actions),
			PendingActions: pending,
			CreatedAt:      inc.CreatedAt,
			UpdatedAt:      inc.UpdatedAt,
			ResolvedAt:     inc.ResolvedAt,
		})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].CreatedAt.After(out[j].CreatedAt) })
	return out
}

func (e *Engine) Status() Status {
	e.mu.Lock()
	defer e.mu.Unlock()
	st := Status{
		Enabled:        true,
		Mode:           "live",
		Provider:       "rules",
		Model:          e.cfg.LLM.Model,
		BaseURL:        displayURL(e.cfg.LLM.BaseURL),
		HasAPIKey:      e.cfg.LLM.APIKey != "",
		AutoRemediate:  e.cfg.AutoRemediate,
		Namespaces:     append([]string{}, e.cfg.Namespaces...),
		IntervalSecond: int(e.cfg.Interval.Seconds()),
		DataDir:        e.store.Dir(),
		Scanning:       e.scanning,
		LastError:      e.lastError,
	}
	if e.llm != nil {
		st.Provider = "openai-compatible"
	}
	if !e.startedAt.IsZero() {
		t := e.startedAt
		st.StartedAt = &t
	}
	if !e.lastScan.IsZero() {
		t := e.lastScan
		st.LastScanAt = &t
	}
	if len(st.Namespaces) == 0 {
		st.Namespaces = []string{"*"}
	}
	for _, inc := range e.incidents {
		st.Counts.Total++
		switch inc.Status {
		case StatusResolved:
			st.Counts.Resolved++
		case StatusIgnored:
			st.Counts.Ignored++
		case StatusFailed:
			st.Counts.Failed++
		case StatusAwaitingApproval:
			st.Counts.Awaiting++
		}
		if inc.Status.IsOpen() {
			st.Counts.Open++
		}
	}
	return st
}

func (e *Engine) update(id string, fn func(*Incident)) *Incident {
	e.mu.Lock()
	inc := e.incidents[id]
	if inc == nil {
		e.mu.Unlock()
		return nil
	}
	fn(inc)
	inc.UpdatedAt = time.Now().UTC()
	if err := e.store.Save(inc); err != nil {
		e.log.Printf("保存事件 %s 失败: %v", id, err)
	}
	clone := cloneIncident(inc)
	e.mu.Unlock()
	return clone
}

func (e *Engine) resolveLocked(inc *Incident, now time.Time, reason string) {
	inc.Status = StatusResolved
	inc.ResolvedAt = &now
	inc.Verification = reason
	inc.UpdatedAt = now
	inc.Report = BuildReport(inc)
	if err := e.store.Save(inc); err != nil {
		e.log.Printf("保存事件 %s 失败: %v", inc.ID, err)
	}
	delete(e.active, inc.Key)
	e.lastClosed[inc.Key] = now
	e.log.Printf("事件 %s 自动恢复: %s", inc.ID, reason)
}

func (e *Engine) newIDLocked(now time.Time) string {
	for i := 0; i < 10; i++ {
		var b [2]byte
		_, _ = rand.Read(b[:])
		id := "INC-" + now.Format("20060102-150405") + "-" + hex.EncodeToString(b[:])
		if _, ok := e.incidents[id]; !ok {
			return id
		}
	}
	return "INC-" + now.Format("20060102-150405") + "-" + fmt.Sprint(now.UnixNano()%10000)
}

func mergeAlert(inc *Incident, a Alert) {
	for i := range inc.Alerts {
		if inc.Alerts[i].Key == a.Key {
			inc.Alerts[i].Count++
			inc.Alerts[i].LastSeen = a.LastSeen
			if a.Severity.Rank() > inc.Alerts[i].Severity.Rank() || inc.Alerts[i].Reason == "" {
				inc.Alerts[i].Severity = a.Severity
				inc.Alerts[i].Reason = a.Reason
				inc.Alerts[i].Message = a.Message
			} else if a.Message != "" && !strings.Contains(inc.Alerts[i].Message, a.Message) {
				inc.Alerts[i].Message += "；" + a.Message
			}
			if a.Pod != "" && !strings.Contains(inc.Alerts[i].Pod, a.Pod) {
				if inc.Alerts[i].Pod == "" {
					inc.Alerts[i].Pod = a.Pod
				} else {
					inc.Alerts[i].Pod += "," + a.Pod
				}
			}
			if a.Severity.Rank() > inc.Severity.Rank() {
				inc.Severity = a.Severity
			}
			return
		}
	}
	inc.Alerts = append(inc.Alerts, a)
}

func normalizeDiagnosis(d *Diagnosis) {
	if d == nil {
		return
	}
	d.Severity = ParseSeverity(string(d.Severity))
	if d.Severity == SeverityInfo && len(d.Actions) > 0 {
		// 模型返回 info 但建议修复，保持 info 也可以；这里不强行升级。
	}
	if d.Confidence < 0 {
		d.Confidence = 0
	}
	if d.Confidence > 1 {
		d.Confidence = 1
	}
	for i := range d.Actions {
		if d.Actions[i].ID == "" {
			d.Actions[i].ID = fmt.Sprintf("a%d", i+1)
		}
		if d.Actions[i].Status == "" {
			d.Actions[i].Status = "proposed"
		}
		if spec, ok := lookupAction(d.Actions[i].Tool); ok && d.Actions[i].Risk == "" {
			d.Actions[i].Risk = spec.Risk
		}
	}
}

func findAction(inc *Incident, id string) *ProposedAction {
	if inc == nil {
		return nil
	}
	for i := range inc.Actions {
		if inc.Actions[i].ID == id {
			return &inc.Actions[i]
		}
	}
	return nil
}

func cloneIncident(inc *Incident) *Incident {
	raw, err := json.Marshal(inc)
	if err != nil {
		cp := *inc
		return &cp
	}
	var out Incident
	if err := json.Unmarshal(raw, &out); err != nil {
		cp := *inc
		return &cp
	}
	return &out
}

func displayURL(raw string) string {
	if strings.TrimSpace(raw) == "" {
		return ""
	}
	u, err := url.Parse(raw)
	if err != nil {
		return ""
	}
	return u.Host
}
