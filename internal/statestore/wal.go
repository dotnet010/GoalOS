// wal.go — WAL envelope 读写与完整性校验（S1-1 / S1-2 / S1-4）。
//
// 行格式（R-1453，本文件为**唯一权威读写实现**）：
//
//	<json>\t<crc32_hex>\t<format_version>\n
//
// 存储完整性三层防线（R-1037/R-1040/R-1041）在本文件中**首次获得读取侧实现**：
//
//	防线一 CRC32 条目级  —— 逐行重算比对
//	防线二 seq 单调性    —— 文件内严格递增
//	防线三 hash chain    —— **单目标（per-goal）** SHA-256 链，genesis=全零 32B
//
// 设计依据：05 §3.19.2 Truth 模型（Commit Point = WAL append+fsync）、
// R-1453（envelope 格式）、R-1104（崩壊恢复唯一算法）、
// R-1686 / M-01（WAL 读取侧校验=**必修安全缺口**——此前零校验）。
//
// **为什么链必须 per-goal**（S1-4）：一个 Store 服务所有 Goal，若 prevHash 全局推进，
// 则单个文件内的链会指向**其它文件**的上一行 ⇒ 单文件链**构造性不可验证**。
// 故：CRC per-line、seq 全局分配（R-1373 不变）、**hash chain per-goal**。
package statestore

import (
	"bufio"
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"hash/crc32"
	"os"
	"path/filepath"
)

// WALFormatVersion 是**当前** envelope 格式版本（R-1453 兼容锚点）。
//
// **v2（2026-09-12 · S1-4 迁移说明）**：防线三的链由**全局**改为 **per-goal**
// （`prevHash` → `prevHashByGoal`）。链语义变了 ⇒ **版本号必须跟着变**，否则
// 「v0.3.5 及更早写的全局链文件」与「本实现写的 per-goal 链文件」**无法区分**——
// 而"无法区分"正是旧文件被冤枉成 `ErrWALCorrupt`（损坏）的根因。
//
// **v1（≤v0.3.5）**：全局链。**仍可解析、仍可回放**（envelope 与 CRC 未变），
// 但**其链在 per-goal 规则下不可校验**（单文件内的 prev_hash 指向别的文件）⇒
// `VerifyWAL` 以独立的 `ErrWALLegacyFormat` 报出，**不报"损坏"**。
//
// ⚠️ **迁移说明**：`R-1685`（会议 #283）已定稿 **JSONL+envelope 为唯一载体**、
// **per-goal 目录布局维持**，且**R-1318 迁移工具随载体定稿失效** ⇒ 本工程**不提供**
// 自动链重建工具。旧 v1 文件的处置见 `05` WAL 迁移节与 PROGRESS.md 的 S1-4 迁移说明。
const WALFormatVersion = "2"

// WALFormatVersionV1 —— v0.3.5 及更早的 envelope 版本（**全局链**）。
//
// 保留为常量而非删除：它是**判别"旧文件"的唯一依据**，也是迁移说明的锚点。
const WALFormatVersionV1 = "1"

// GenesisHash 是每个 Goal 链的创世前驱（全零 32 字节，hex 表示）。
const GenesisHash = "0000000000000000000000000000000000000000000000000000000000000000"

// ErrWALCorrupt 表示 WAL 行损坏（格式/CRC/链/序号任一不成立）。
var ErrWALCorrupt = errors.New("statestore: WAL 损坏")

// ErrWALLegacyFormat 表示该 WAL 由**旧格式**（`format_version=1`，≤v0.3.5）写入：
// 其防线三为**全局链**，在 per-goal 规则下**不可校验**。
//
// **为什么必须与 `ErrWALCorrupt` 分立**：二者对调用方的含义相反——
//   - `ErrWALCorrupt` = 「数据可能被篡改/损坏」⇒ 应当停服并告警；
//   - `ErrWALLegacyFormat` = 「数据没被篡改，只是**格式旧**、链不可校验」⇒ 应当走**迁移**路径。
//
// 若混为一谈，升级用户的**未损坏**数据会被判成损坏而拒绝启动（重启即砖），
// 且拿到的报告是错的——这正是本工程反复处理的「错误归因」形态。
//
// **仍是 fail-closed**：不可校验 ⇒ **不返回 nil**（不得静默放行旧格式）。
var ErrWALLegacyFormat = errors.New("statestore: WAL 旧格式（format_version=1，全局链）——链在 per-goal 规则下不可校验，须迁移")

// WALRecord 是 envelope 行的结构化表示。
type WALRecord struct {
	JSON          []byte // 行首 JSON 部分——调用方 Unmarshal 用
	CRC32         uint32 // 行内声明的 CRC32
	FormatVersion string // 格式版本
	Raw           []byte // 完整原始行（不含换行）——供链校验与存证
	LineNo        int    // 1-based 行号（报错定位）
}

// ParseWALLine 解析单行 envelope。
//
// 严格模式：**任何**格式不符均返回错误——不得静默跳过。
// 旧实现的 `continue on unmarshal error` 正是"逐行静默丢弃"之源
// （recovery.go 对含 envelope 后缀的整行 Unmarshal 必失败 ⇒ 全部事件被丢弃却上报已回放）。
func ParseWALLine(line []byte, lineNo int) (WALRecord, error) {
	rec := WALRecord{Raw: append([]byte(nil), line...), LineNo: lineNo}

	parts := bytes.SplitN(line, []byte{'\t'}, 3)
	if len(parts) != 3 {
		return rec, fmt.Errorf("%w: 第 %d 行缺少 envelope 分隔符（期望 <json>\\t<crc32>\\t<ver>，实得 %d 段）",
			ErrWALCorrupt, lineNo, len(parts))
	}
	rec.JSON = append([]byte(nil), parts[0]...)
	rec.FormatVersion = string(parts[2])

	sum, err := hex.DecodeString(string(parts[1]))
	if err != nil || len(sum) != 4 {
		return rec, fmt.Errorf("%w: 第 %d 行 crc32 字段非法 %q", ErrWALCorrupt, lineNo, parts[1])
	}
	rec.CRC32 = uint32(sum[0])<<24 | uint32(sum[1])<<16 | uint32(sum[2])<<8 | uint32(sum[3])

	// 版本域封闭：本实现认识 v2（当前）与 v1（旧全局链，仍可读）；其余一律判损坏。
	if rec.FormatVersion != WALFormatVersion && rec.FormatVersion != WALFormatVersionV1 {
		return rec, fmt.Errorf("%w: 第 %d 行 format_version=%q 不受支持（本实现支持 %q 与 %q）",
			ErrWALCorrupt, lineNo, rec.FormatVersion, WALFormatVersion, WALFormatVersionV1)
	}
	return rec, nil
}

// crcOfJSON 计算 envelope 中 CRC32 的输入（= JSON 部分的确切字节，R-1453）。
func crcOfJSON(jsonPart []byte) uint32 { return crc32.ChecksumIEEE(jsonPart) }

// FormatWALLine 组装一行 envelope（写入侧唯一实现，与 ParseWALLine 互为逆）。
func FormatWALLine(jsonPart []byte) []byte {
	line := make([]byte, 0, len(jsonPart)+16)
	line = append(line, jsonPart...)
	line = append(line, '\t')
	line = append(line, []byte(fmt.Sprintf("%08x", crcOfJSON(jsonPart)))...)
	line = append(line, '\t')
	line = append(line, WALFormatVersion...)
	return line
}

// ─────────────────────── 校验器（S1-2 · 关账 M-01）───────────────────────

// VerifyWAL 校验单个 Goal 的 events.jsonl 全链。
//
// 逐行执行三层校验，**fail-closed**：
//   - 防线一：重算 CRC32 与行内声明比对
//   - 防线二：seq 在文件内**严格递增**
//   - 防线三：prev_hash 与上一条目 JSON 的 SHA-256 比对（**本 Goal 内**自洽链）
//
// 首个分歧 ⇒ 返回错误并**报出文件+行号**（不断言"后面都对"，也不跳过）。
// 文件不存在 ⇒ 返回 nil（尚无事件属正常）。
func (s *Store) VerifyWAL(goalID string) error {
	path := filepath.Join(s.baseDir, goalID, "events.jsonl")
	f, err := os.Open(path)
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("statestore: 打开 %s 失败: %w", path, err)
	}
	defer f.Close()

	scanner := bufio.NewScanner(f)
	scanner.Buffer(make([]byte, 0, 64*1024), 4*1024*1024)

	var (
		lineNo   int
		prevHash = GenesisHash
		prevSeq  int
		havePrev bool
		// legacy —— 本文件含 `format_version=1`（全局链）记录。
		// 防线三对这类文件**不适用**（其链跨文件），故跳过链校验，改为在末尾以
		// `ErrWALLegacyFormat` 报出——**不是**"损坏"，也**不是**"通过"。
		legacy bool
	)
	for scanner.Scan() {
		lineNo++
		raw := scanner.Bytes()
		if len(bytes.TrimSpace(raw)) == 0 {
			continue // 容忍尾部空行
		}
		rec, perr := ParseWALLine(raw, lineNo)
		if perr != nil {
			return fmt.Errorf("%s: %w", path, perr)
		}

		if rec.FormatVersion == WALFormatVersionV1 {
			legacy = true
		}

		// 防线一：CRC32 —— **与版本无关，照跑**。旧格式不是"免检牌"：
		// 真损坏（CRC 不符）仍须报 `ErrWALCorrupt`，不得因文件旧而豁免。
		if got := crcOfJSON(rec.JSON); got != rec.CRC32 {
			return fmt.Errorf("%w: %s 第 %d 行 CRC32 不符（声明 %08x，实算 %08x）——"+
				"R-1453/R-1104「CRC 不匹配→fail-closed 停服」", ErrWALCorrupt, path, lineNo, rec.CRC32, got)
		}

		// 防线二 + 防线三：解析 seq / prev_hash
		var meta struct {
			Seq      int    `json:"seq"`
			PrevHash string `json:"prev_hash"`
		}
		if uerr := jsonUnmarshal(rec.JSON, &meta); uerr != nil {
			return fmt.Errorf("%w: %s 第 %d 行 JSON 解析失败: %v", ErrWALCorrupt, path, lineNo, uerr)
		}
		if havePrev && meta.Seq <= prevSeq {
			return fmt.Errorf("%w: %s 第 %d 行 seq=%d 未严格递增（上行 %d）——防线二（R-1040）",
				ErrWALCorrupt, path, lineNo, meta.Seq, prevSeq)
		}
		// 防线三：per-goal 链 —— **仅对 v2 适用**。v1 的链是全局的（指向别的文件），
		// 在单文件内校验必然"第一行就对不上"；那不是损坏，是格式差异（见 legacy 说明）。
		if !legacy && meta.PrevHash != prevHash {
			return fmt.Errorf("%w: %s 第 %d 行 prev_hash=%s 与前驱不符（期望 %s）——防线三（R-1041，per-goal 链）",
				ErrWALCorrupt, path, lineNo, meta.PrevHash, prevHash)
		}

		prevHash = sha256Hex(rec.JSON)
		prevSeq = meta.Seq
		havePrev = true
	}
	if err := scanner.Err(); err != nil {
		return fmt.Errorf("statestore: 读取 %s 失败: %w", path, err)
	}
	// 旧格式：CRC/seq 都验过了（真损坏已在上面报出），但**链不可校验** ⇒ 不以 nil 收场。
	if legacy {
		return fmt.Errorf("%w — 文件: %s。**处置**：R-1685 已定稿 per-goal 布局并废止迁移工具"+
			"（R-1318 失效）⇒ 本工程不自动重建旧链；请按 05 WAL 迁移节的说明归档旧文件后重启"+
			"（该文件的事件**仍可回放**——`ReplayRecords` 不依赖链）。",
			ErrWALLegacyFormat, path)
	}
	return nil
}

// VerifyAllWALs 校验 baseDir 下全部 Goal 的 WAL。
// 首个失败即返回（不累积——调用方按 fail-closed 处理）。
func (s *Store) VerifyAllWALs() error {
	entries, err := os.ReadDir(s.baseDir)
	if err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		return fmt.Errorf("statestore: 扫描 %s 失败: %w", s.baseDir, err)
	}
	n := 0
	for _, e := range entries {
		if !e.IsDir() {
			continue
		}
		if err := s.VerifyWAL(e.Name()); err != nil {
			return err
		}
		n++
	}
	return nil
}

// bootstrap 从既有 WAL 再水化**写侧**状态（S1-3）：
//   - `globalSeq` = **全部 Goal** 的最大 seq（防线二=全局单调，跨文件取最大）
//   - `prevHashByGoal[goal]` = 该 Goal **末条 JSON** 的 SHA-256（防线三 per-goal 链头）
//
// **为什么必须做**：`Store` 的写侧状态在进程内，重启即全丢；而 WAL 是持久真相层。
// 不再水化 ⇒ 重启后首条新事件拿到 `seq=1` + `prev_hash=genesis` ⇒ 文件内 seq 不再严格
// 递增、链在末条处断裂 ⇒ **下一次启动** `VerifyWAL`（已 fail-closed）判坏 ⇒
// **daemon 永久拒绝启动**。即：读取侧 fail-closed 之后，再水化从"优化"变为"必要配套"。
//
// 判据与读取侧校验**同源**（均走 `ParseWALLine`），不另立解析口径。
// 空目录 / 无 WAL ⇒ 无害 no-op（首次启动即 genesis）。
func (s *Store) bootstrap() error {
	entries, err := os.ReadDir(s.baseDir)
	if err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		return fmt.Errorf("statestore: bootstrap 扫描 %s 失败: %w", s.baseDir, err)
	}

	var maxSeq int64
	for _, e := range entries {
		if !e.IsDir() {
			continue
		}
		goalID := e.Name()
		path := filepath.Join(s.baseDir, goalID, "events.jsonl")
		f, ferr := os.Open(path)
		if os.IsNotExist(ferr) {
			continue
		}
		if ferr != nil {
			return fmt.Errorf("statestore: bootstrap 打开 %s 失败: %w", path, ferr)
		}

		scanner := bufio.NewScanner(f)
		scanner.Buffer(make([]byte, 0, 64*1024), 4*1024*1024)
		var lineNo int
		for scanner.Scan() {
			lineNo++
			raw := scanner.Bytes()
			if len(bytes.TrimSpace(raw)) == 0 {
				continue // 容忍尾部空行（与 VerifyWAL 同判据）
			}
			rec, perr := ParseWALLine(raw, lineNo)
			if perr != nil {
				f.Close()
				return fmt.Errorf("%s: %w", path, perr)
			}
			var meta struct {
				Seq int64 `json:"seq"`
			}
			if uerr := jsonUnmarshal(rec.JSON, &meta); uerr != nil {
				f.Close()
				return fmt.Errorf("%w: %s 第 %d 行 JSON 解析失败: %v", ErrWALCorrupt, path, lineNo, uerr)
			}
			if meta.Seq > maxSeq {
				maxSeq = meta.Seq
			}
			// 逐行覆盖 ⇒ 循环结束即该 Goal 的**末条**哈希。
			// 存原始 [32]byte（与 Append 的 `sha256.Sum256(data)` 同形制），
			// 非 hex 串——hex 化在写行时由 Append 做。
			s.prevHashByGoal[goalID] = sha256.Sum256(rec.JSON)
		}
		serr := scanner.Err()
		f.Close()
		if serr != nil {
			return fmt.Errorf("statestore: bootstrap 读取 %s 失败: %w", path, serr)
		}
	}

	s.globalSeq = maxSeq
	return nil
}

// ensureBootstrapped 幂等地执行再水化。**调用方须持有 s.mu**。
// 失败即返回错误（fail-closed）：宁可拒绝启动，也不得以假的 seq/链头继续写。
func (s *Store) ensureBootstrapped() error {
	if s.bootstrapped {
		return nil
	}
	if err := s.bootstrap(); err != nil {
		return err
	}
	s.bootstrapped = true
	return nil
}

// ReplayRecords 回放并返回**结构化** WAL 记录（供校验器与需要 Raw 的调用方使用）。
func (s *Store) ReplayRecords(goalID string, fromSeq int) ([]WALRecord, error) {
	path := filepath.Join(s.baseDir, goalID, "events.jsonl")
	f, err := os.Open(path)
	if os.IsNotExist(err) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("statestore: 打开 %s 失败: %w", path, err)
	}
	defer f.Close()

	var out []WALRecord
	scanner := bufio.NewScanner(f)
	scanner.Buffer(make([]byte, 0, 64*1024), 4*1024*1024)
	lineNo := 0
	for scanner.Scan() {
		lineNo++
		raw := scanner.Bytes()
		if len(bytes.TrimSpace(raw)) == 0 {
			continue
		}
		rec, perr := ParseWALLine(raw, lineNo)
		if perr != nil {
			// fail-closed：格式损坏不得静默跳过（旧实现 continue 即静默丢弃之源）
			return nil, fmt.Errorf("%s: %w", path, perr)
		}
		if fromSeq > 0 {
			var meta struct {
				Seq int `json:"seq"`
			}
			if uerr := jsonUnmarshal(rec.JSON, &meta); uerr != nil {
				return nil, fmt.Errorf("%w: %s 第 %d 行 JSON 解析失败: %v", ErrWALCorrupt, path, lineNo, uerr)
			}
			if meta.Seq <= fromSeq {
				continue
			}
		}
		out = append(out, rec)
	}
	if err := scanner.Err(); err != nil {
		return nil, fmt.Errorf("statestore: 读取 %s 失败: %w", path, err)
	}
	return out, nil
}

// jsonUnmarshal / sha256Hex 是本文件的薄封装——仅用于让校验路径的两次调用点
// 保持一致的错误上下文；实现直连标准库。
func jsonUnmarshal(b []byte, v interface{}) error { return json.Unmarshal(b, v) }

func sha256Hex(b []byte) string {
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}
