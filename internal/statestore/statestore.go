// Package statestore 实现 GoalOS State Store——Event Sourcing 持久化层。
//
// 核心特性：
//   - events.jsonl：append-only。Source of Truth。fsync 保证持久性
//   - state.json：可重建状态快照。原子写入（tmp + rename）
//   - 启动回放：从 snapshot + 增量 events 重建状态。幂等
//
// 设计依据：05 架构文档 §3、§10、R196、R219。
package statestore

import (
	"bufio"
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"sync"
	"time"

	"github.com/goalos/goalos/pkg/events"
)

// GoalState 是一个 Goal 的状态投影 + Checkpoint（v0.1.0 类型安全重写 R-362）。
// 可从 events.jsonl 完全重建——非 Source of Truth。符合 Projection over State 原则。
type GoalState struct {
	GoalID            string   `json:"goal_id"`
	InternalState     string   `json:"internal_state"` // Draft|Planned|Running|Paused|Failed|Completed
	LastAppliedSeq    int      `json:"last_applied_seq"`
	NodeID            string   `json:"node_id,omitempty"`
	NodeIDs           []string `json:"node_ids,omitempty"`      // R-839: 多节点支持
	CompletedNodes    []string `json:"completed_nodes,omitempty"`
	ArtifactPaths     []string `json:"artifact_paths,omitempty"`
	TokenIDs          []string `json:"token_ids,omitempty"`
	ApprovalPending   bool     `json:"approval_pending,omitempty"`   // v0.1.0: 是否有待审批 Action
	DataSharingApproved bool   `json:"data_sharing_approved,omitempty"` // v0.1.0: 数据外发是否已确认
	ActiveActions     int      `json:"active_actions,omitempty"`     // 当前并发 Action 数
	PipelineState     *PipelineSnapshot `json:"pipeline_state,omitempty"`
}

// PipelineSnapshot 记录 PipelineRunner 在 Wait 期间的执行位置（v0.1.0；
// S'-12 改名映射表——原 PipelineState 并入 scheduler 侧字段后更名）。
// 不作为独立文件持久化——是 Snapshot 的字段，从 PipelinePaused 事件推导。
type PipelineSnapshot struct {
	ResumePoint      string   `json:"resume_point"`               // 恢复节点 ID
	ResumePrimitive  string   `json:"resume_primitive"`           // 恢复后从哪个原语继续："check"|"exec"|"wait"|"decide"（PipelinePrimitive 四值，R-1112）
	WaitReason       string   `json:"wait_reason"`                // "approval"|"dependency"|"resource"
	TimeoutAt        string   `json:"timeout_at"`                 // ISO 8601 超时时间
	PendingActionIDs []string `json:"pending_action_ids,omitempty"` // 等待中的 Action ID 列表
	CompletedNodes   []string `json:"completed_nodes,omitempty"`    // 已完成节点（scheduler 侧字段并入——S'-12 字段重叠合并）
}

// Store 管理事件持久化和状态投影。
// 线程安全——每个 Store 实例内部串行写入。
//
// 存储完整性三层防线（R-1037/R-1040/R-1041——中文序数命名 R-1114）：
//   防线一=CRC32 条目级（每条目 CRC32 校验和）
//   防线二=seq 单调性（全局单调递增序号）
//   防线三=hash chain（每条目 prev_hash=上一条目 SHA-256，genesis=全零 32B）
type Store struct {
	baseDir     string     // ~/.goalos/events/
	mu          sync.Mutex
	eventCount  int        // v0.1.0 R-372: 每 N=100 触发快照
	snapshotFn  func(goalID string) // v0.1.0: 快照回调
	// 三层防线状态（R-1037/R-1041）：
	globalSeq int64 // 防线二：全局单调递增序号（WAL 写入器分配）
	// 防线三：**单目标（per-goal）** 链头 —— key=goalID，value=该 Goal 末条 JSON 的 SHA-256。
	// S1-4（2026-09-11）：原为单一全局 prevHash，而文件按 Goal 分开 ⇒ 单文件内的链指向
	// **别的文件**的上一行 ⇒ 单文件链构造性不可验证。改 per-goal 后每个文件自洽可验。
	prevHashByGoal map[string][32]byte
	// S1-3（2026-09-12）：写侧状态是否已从既有 WAL 再水化。进程内标志——重启即 false。
	bootstrapped bool
}

// New 创建一个 Store。
func New(baseDir string) *Store {
	return &Store{baseDir: baseDir, prevHashByGoal: make(map[string][32]byte)}
}

// SetSnapshotCallback 设置快照回调（v0.1.0 R-372: N=100 定期快照）。
func (s *Store) SetSnapshotCallback(fn func(goalID string)) { s.snapshotFn = fn }

// Append 向 Goal 的 events.jsonl 追加一个事件。
// 调用 fsync 保证持久性。O_APPEND 保证 POSIX 原子写入。
//
// R-1384 (P-7 实测): 快照回调必须在 s.mu 临界区之外执行——daemon 注册的回调
// （main.go R-383 接线）会重入 SaveSnapshot（再次 s.mu.Lock()），而 Go sync.Mutex
// 不可重入：锁内调用回调即自锁死锁。因此锁内只完成事件文件追加并记录"是否需要
// 快照"标志，锁释放后再调用 snapshotFn。触发条件数值不变（每 N=100 事件）。
func (s *Store) Append(goalID string, evt events.Event) error {
	s.mu.Lock()

	// S1-3：写侧再水化——**必须在分配 seq / 取链头之前**，否则重启后首条会拿到
	// seq=1 + genesis（见 bootstrap 注释）。幂等；失败即 fail-closed 拒绝写入。
	if err := s.ensureBootstrapped(); err != nil {
		s.mu.Unlock()
		return err
	}

	dir := filepath.Join(s.baseDir, goalID)
	if err := os.MkdirAll(dir, 0755); err != nil {
		s.mu.Unlock()
		return fmt.Errorf("statestore: 创建目录失败: %w", err)
	}

	f, err := os.OpenFile(
		filepath.Join(dir, "events.jsonl"),
		os.O_APPEND|os.O_CREATE|os.O_WRONLY,
		0600,
	)
	if err != nil {
		s.mu.Unlock()
		return fmt.Errorf("statestore: 打开 events.jsonl 失败: %w", err)
	}

	// ── 提交点后移（S1-5 · 05 §3.19.2「Commit Point = WAL append+fsync」）──
	// 旧实现把 globalSeq++ / prevHash 推进放在 Write/Sync **之前** ⇒ 写失败时节拍已跳、
	// 链头已指向**从未落盘的哈希**（提交点被提前声明）。新实现：先算候选值，
	// 写入 + fsync **均成功之后**才提交节拍与链头。

	// 防线二：seq 全局唯一分配（R-1373 不变——发布方不设 Seq）
	nextSeq := s.globalSeq + 1
	evt.Seq = int(nextSeq)

	// 防线三：hash chain —— **单目标**链（S1-4）。该 Goal 无前驱 ⇒ genesis。
	if prev, ok := s.prevHashByGoal[goalID]; ok {
		evt.PrevHash = hex.EncodeToString(prev[:])
	} else {
		evt.PrevHash = GenesisHash
	}

	data, err := json.Marshal(evt)
	if err != nil {
		f.Close()
		s.mu.Unlock()
		return fmt.Errorf("statestore: 编码事件失败: %w", err)
	}
	// 防线一：CRC32 在 FormatWALLine 内计算（计算输入=JSON 部分确切字节，R-1453）
	line := append(FormatWALLine(data), '\n')

	if _, err := f.Write(line); err != nil {
		f.Close()
		s.mu.Unlock()
		return fmt.Errorf("statestore: 写入事件失败: %w", err)
	}
	if err := f.Sync(); err != nil {
		f.Close()
		s.mu.Unlock()
		return fmt.Errorf("statestore: fsync 失败: %w", err)
	}
	f.Close()

	// ── 提交点：append + fsync 均成功，此刻才提交（S1-5）──
	s.globalSeq = nextSeq
	s.prevHashByGoal[goalID] = sha256.Sum256(data)

	s.eventCount++
	// v0.1.0 R-372: 每 N=100 事件触发快照（阈值不变）。
	needsSnapshot := s.eventCount%SnapshotInterval == 0 && s.snapshotFn != nil
	s.mu.Unlock()

	// R-1384: 回调移至锁外——允许回调重入 Store（SaveSnapshot/Append）。
	if needsSnapshot {
		s.snapshotFn(goalID)
	}
	return nil
}

// Replay 从 events.jsonl 回放事件。
// fromSeq 是排除边界——只回放 seq > fromSeq 的事件。
// fromSeq=0 回放全部事件。
func (s *Store) Replay(goalID string, fromSeq int) ([]json.RawMessage, error) {
	path := filepath.Join(s.baseDir, goalID, "events.jsonl")
	f, err := os.Open(path)
	if os.IsNotExist(err) {
		return nil, nil // 尚无事件——正常
	}
	if err != nil {
		return nil, fmt.Errorf("statestore: 打开 events.jsonl 失败: %w", err)
	}
	defer f.Close()

	var events []json.RawMessage
	scanner := bufio.NewScanner(f)
	scanner.Buffer(make([]byte, 0, 64*1024), 4*1024*1024)
	lineNo := 0
	for scanner.Scan() {
		lineNo++
		line := scanner.Bytes()
		if len(bytes.TrimSpace(line)) == 0 {
			continue // 容忍尾部空行
		}
		// S1-1（2026-09-11 重写）：走 ParseWALLine 取 **JSON 部分**。
		// 旧实现把 `full`（含 `\t<crc32>\t<ver>` 后缀的**整行**）交付下游——
		// recovery.go:78 对其 json.Unmarshal 必报 "invalid character '\\t' after
		// top-level value" ⇒ 走 continue ⇒ **全部事件被静默丢弃**，而
		// recovery.go:71 仍上报 EventsReplayed=len(evts)（读了几行报几条，实应用 0 条）。
		rec, perr := ParseWALLine(line, lineNo)
		if perr != nil {
			// fail-closed：格式损坏**不得**静默跳过（continue 即静默丢弃之源）。
			return nil, fmt.Errorf("%s: %w", path, perr)
		}
		var evt struct{ Seq int `json:"seq"` }
		if err := json.Unmarshal(rec.JSON, &evt); err != nil {
			return nil, fmt.Errorf("%w: %s 第 %d 行 JSON 解析失败: %v", ErrWALCorrupt, path, lineNo, err)
		}
		if evt.Seq > fromSeq {
			// 复制字节——scanner.Bytes() 是临时缓冲区
			events = append(events, append(json.RawMessage(nil), rec.JSON...))
		}
	}
	return events, scanner.Err()
}

// LoadState 加载最新的状态快照 state.json。
// 如果文件不存在——返回空的 GoalState（无事件被应用）。
func (s *Store) LoadState(goalID string) (*GoalState, error) {
	// S2（2026-09-12）：函数体逐字移入 `loadStateLocked`（mark_completed.go），
	// 使 `MarkNodeCompleted` 能在**同一临界区**内完成「检查-插入-落盘」。
	// 本方法**不加锁**——与改前语义一致。
	return s.loadStateLocked(goalID)
}

// SaveSnapshot 写入带 seq 的快照到 snapshots/ 目录（R151, R196）。
// O(1) 冷启动：启动时加载最新 snapshot + 回放增量事件（最多 99 条）。
func (s *Store) SaveSnapshot(goalID string, state *GoalState) error {
	s.mu.Lock()
	defer s.mu.Unlock()

	snapDir := filepath.Join(s.baseDir, goalID, "snapshots")
	if err := os.MkdirAll(snapDir, 0755); err != nil {
		return fmt.Errorf("statestore: 创建 snapshots 目录失败: %w", err)
	}

	path := filepath.Join(snapDir, fmt.Sprintf("snapshot-%d.json", state.LastAppliedSeq))
	tmp := path + ".tmp"
	f, err := os.Create(tmp)
	if err != nil {
		return fmt.Errorf("statestore: 创建 snapshot 临时文件失败: %w", err)
	}
	if err := json.NewEncoder(f).Encode(state); err != nil {
		f.Close()
		return fmt.Errorf("statestore: 编码 snapshot 失败: %w", err)
	}
	f.Close()
	return renameWithRetry(tmp, path)
}

// renameWithRetry Windows 瞬态文件锁防护（2026-08-31 实机实证——
// TestWaitMore_ExtendsGoalRunnerTimeout 红：Defender/索引器扫描新建 .tmp 期间
// rename=Access is denied 瞬态；历史事故同族同修法）。
// 瞬态拒绝短退避重试；非权限错误立即返回（不掩盖真实故障）。
func renameWithRetry(oldpath, newpath string) error {
	err := os.Rename(oldpath, newpath)
	if err == nil || !errors.Is(err, fs.ErrPermission) {
		return err
	}
	for i := 0; i < 5; i++ {
		time.Sleep(time.Duration(20*(i+1)) * time.Millisecond)
		if err = os.Rename(oldpath, newpath); err == nil || !errors.Is(err, fs.ErrPermission) {
			return err
		}
	}
	return err
}

// LoadLatestSnapshot 加载最新的快照（seq 最大）。
func (s *Store) LoadLatestSnapshot(goalID string) (*GoalState, error) {
	snapDir := filepath.Join(s.baseDir, goalID, "snapshots")
	entries, err := os.ReadDir(snapDir)
	if err != nil {
		return &GoalState{GoalID: goalID}, nil // 无快照——正常
	}

	var latest *GoalState
	// latestSeq=-1：seq=0 的快照（任何事件写入前的首个快照，LastAppliedSeq=0）
	// 必须可被选中——0 作初值会因 `seq > latestSeq` 排除 snapshot-0.json。
	var latestSeq = -1
	for _, e := range entries {
		var seq int
		if _, err := fmt.Sscanf(e.Name(), "snapshot-%d.json", &seq); err != nil {
			continue
		}
		if seq > latestSeq {
			latestSeq = seq
			data, err := os.ReadFile(filepath.Join(snapDir, e.Name()))
			if err != nil {
				continue
			}
			var s GoalState
			if err := json.Unmarshal(data, &s); err == nil {
				latest = &s
			}
		}
	}
	if latest == nil {
		return &GoalState{GoalID: goalID}, nil
	}
	return latest, nil
}

// SaveState 持久化状态快照 state.json。使用原子写入（写入 .tmp → rename）。
func (s *Store) SaveState(goalID string, state *GoalState) error {
	// S2（2026-09-12）：函数体逐字移入 `saveStateLocked`（mark_completed.go）。
	// 本方法**保留取锁**——与改前语义一致。
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.saveStateLocked(goalID, state)
}
