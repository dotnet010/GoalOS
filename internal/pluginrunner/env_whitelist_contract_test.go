// env_whitelist_contract_test.go——TC-RT-031c（12 清单 F 节 TC-RT-031 三子句之 c——
// 密钥材料不跨进程传递=子进程 env 构造侧隔离断言；R-1557 口径：/proc 事后读取 darwin
// 不可用弃用，构造侧断言=唯一载体）。断言来源=06 §X.8 密钥纪律+Kees N16 既有修复。
package pluginrunner

import (
	"strings"
	"testing"
)

// TestChildEnv_Whitelist 子进程环境白名单（构造侧）：
// (1)env=固定四键白名单（PATH/HOME/GOALOS_WORKSPACE/GOALOS_TMP）
// (2)密钥材料变量（GOALOS_SECRET_KEY/daemon_secret/secrets.key 内容/Token 明文）永不入列
// (3)daemon 侧注入敏感变量后白名单不变（构造与环境无关——白名单硬编码非透传）。
func TestChildEnv_Whitelist(t *testing.T) {
	// (3)daemon 侧注入敏感变量（模拟泄漏场景——构造侧必须不受影响）
	t.Setenv("GOALOS_SECRET_KEY", "supersecret")
	t.Setenv("DAEMON_SECRET", "alsosensitive")
	t.Setenv("GOCOVERDIR", "")

	env := childEnv(ExecConfig{WorkDir: "/tmp/ws", TmpDir: "/tmp/tmp"})

	// (1)白名单键集钉死（四键，顺序无关）
	allowed := map[string]bool{"PATH": true, "HOME": true, "GOALOS_WORKSPACE": true, "GOALOS_TMP": true}
	if len(env) != 4 {
		t.Fatalf("白名单键数=%d 应=4（%v）", len(env), env)
	}
	for _, kv := range env {
		key, _, _ := strings.Cut(kv, "=")
		if !allowed[key] {
			t.Fatalf("白名单外变量泄漏入子进程环境: %q", key)
		}
	}
	// (2)敏感材料键与值均不出现
	for _, kv := range env {
		if strings.Contains(kv, "supersecret") || strings.Contains(kv, "alsosensitive") ||
			strings.Contains(strings.ToUpper(kv), "SECRET") || strings.Contains(strings.ToUpper(kv), "TOKEN") {
			t.Fatalf("敏感材料入子进程环境: %q", kv)
		}
	}
	// 防锚定退化：白名单值实际生效（PATH 非空）
	seen := map[string]bool{}
	for _, kv := range env {
		k, v, _ := strings.Cut(kv, "=")
		seen[k] = v != ""
	}
	if !seen["PATH"] || !seen["GOALOS_WORKSPACE"] {
		t.Fatalf("白名单值未生效: %v", env)
	}
}

// TestChildEnv_CoverageUsesSandboxTmp — layer: contract, lane: routine。
// go test -cover 的重 exec helper 必须拿到 GOCOVERDIR，否则 Go runtime 向 stderr 报警并触发严格预检失败。
// 只传非 secret 的覆盖率变量，且值必须是本子进程可写的沙箱 tmp，不透传父 coverage 目录。
func TestChildEnv_CoverageUsesSandboxTmp(t *testing.T) {
	parentCover := t.TempDir()
	sandboxTmp := t.TempDir()
	t.Setenv("GOCOVERDIR", parentCover)
	t.Setenv("GOALOS_SECRET_KEY", "coverage-secret-must-not-cross")

	env := childEnv(ExecConfig{WorkDir: t.TempDir(), TmpDir: sandboxTmp})
	allowed := map[string]bool{"PATH": true, "HOME": true, "GOALOS_WORKSPACE": true, "GOALOS_TMP": true, "GOCOVERDIR": true}
	seen := map[string]string{}
	for _, kv := range env {
		key, value, _ := strings.Cut(kv, "=")
		if !allowed[key] {
			t.Fatalf("coverage 模式引入白名单外变量: %q", key)
		}
		if _, duplicate := seen[key]; duplicate {
			t.Fatalf("coverage 模式变量重复: %q", key)
		}
		seen[key] = value
		if strings.Contains(kv, "coverage-secret-must-not-cross") || strings.Contains(kv, parentCover) {
			t.Fatalf("secret 或父 coverage 目录透传进子进程: %q", kv)
		}
	}
	if len(env) != 5 || seen["GOCOVERDIR"] != sandboxTmp {
		t.Fatalf("coverage 子进程应且只应增加沙箱内 GOCOVERDIR: len=%d got=%q want=%q", len(env), seen["GOCOVERDIR"], sandboxTmp)
	}
}
