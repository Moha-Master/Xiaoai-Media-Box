// 壳与原厂 mediaplayer 的 ubus 契约回归。
//
// 为什么需要它：自研壳替换 /usr/bin/mediaplayer 时用的是**同名对象**，米家 App、
// 云端 remote/ubus、NAS 服务端全都按原厂的调用契约发指令。少一个方法、改一个字段名，
// 表现都是「某条链路静默失灵」——没有错误、没有日志，只有功能不见了。这类问题在真机上
// 极难归因（我们已经在 window_pull / loadmore 上吃过一次「静默降级」的亏）。
//
// 所以这里用纯静态比对：解析 src/shell.c 的 mp_methods[] 与各 pol_* 定义，
// 对照 contract_stock.json（真机 `ubus -v list mediaplayer` 抓下来的原厂基线）。
// **不需要设备、不需要交叉编译、不需要联网**，go test ./device/... 就能跑。
//
// 放在 tests/contract/ 而不是 tests/ 下：tests/ 里是主机侧 C 单测，
// Go 包不允许同目录混非 cgo 的 .c 文件。
//
// 契约真的变了怎么办（比如刻意新增一个自有方法）：
//  1. 先确认是有意变更，而不是笔误；
//  2. 在 knownDivergences 里登记，并写清理由；
//  3. 如果原厂基线本身要更新（换了 ROM），重新在原厂壳上抓一次：
//     ssh <stock 设备> 'ubus -v list mediaplayer' > /tmp/ubus.txt
//     再用本文件同级目录的解析逻辑重生成 contract_stock.json（别手抄，会漏字段）。
//     原厂壳随时可得：`mount -t squashfs -o ro /dev/nand0p3 /mnt` 取 /mnt/usr/bin/mediaplayer。
package contract

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"testing"
)

// golden 是 contract_stock.json 的结构。
type golden struct {
	Meta    map[string]any               `json:"_meta"`
	Methods map[string]map[string]string `json:"methods"`
}

// knownDivergences 是**已确认**的壳与原厂差异登记表。
//
// 这张表是双向锁死的：表里登记的差异必须真实存在，实际差异也必须在表里。
// 也就是说——将来谁把某个偏差修好了，这个测试一样会失败，提醒他回来删掉这条记录，
// 而不是让一条过期的豁免永久掩盖真实状态。
type divergence struct {
	// missingOnShell：原厂有、壳没有的字段（字段名 → 类型）。
	missingOnShell map[string]string
	// extraOnShell：壳有、原厂没有的字段。
	extraOnShell map[string]string
	// reason 必须说明「为什么允许这样」，否则不该进这张表。
	reason string
}

var knownDivergences = map[string]divergence{
	"player_play_url": {
		extraOnShell: map[string]string{"live_sources": "String", "live_key": "String"},
		reason: "增强壳扩展：直播多线路由设备侧自动换线，服务端下发整组线路（live_sources）" +
			"与频道 Key（live_key）；原厂壳忽略这两个额外字段，只播 url（仅手动选线）。",
	},
	"player_play_commad": {
		missingOnShell: map[string]string{"type": "String"},
		extraOnShell:   map[string]string{"command": "String"},
		reason: "待修，当前无害。原厂字段名是 type（方法名 commad 本身是原厂的拼写错误，" +
			"但它是契约的一部分，不要顺手「修正」成 command）。壳的 pol_command 写成了 command。" +
			"之所以现在没出问题：h_play_command 是空实现（只 reply_code(0)，不解析任何参数），" +
			"取不到值也没有行为差异。一旦真去实现这条命令，按 C_CMD 取值就拿不到云端下发的 type。" +
			"修法：shell.c 的 pol_command 把 .name 改回 \"type\"（handler 按 enum 下标取值，不需要动）。",
	},
}

func loadGolden(t *testing.T) golden {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join("contract_stock.json"))
	if err != nil {
		t.Fatalf("读取原厂契约基线失败（文件应与本 .go 同目录）：%v", err)
	}
	var g golden
	if err := json.Unmarshal(raw, &g); err != nil {
		t.Fatalf("解析 contract_stock.json 失败：%v", err)
	}
	if len(g.Methods) == 0 {
		t.Fatal("contract_stock.json 的 methods 为空，基线本身有问题")
	}
	return g
}

var (
	rePolicyStart = regexp.MustCompile(`^static const struct blobmsg_policy\s+(pol_\w+)\s*\[\]\s*=\s*\{`)
	rePolicyField = regexp.MustCompile(`\.name\s*=\s*"([^"]+)"\s*,\s*\.type\s*=\s*BLOBMSG_TYPE_(\w+)`)
	reMethod      = regexp.MustCompile(`^\s*UBUS_METHOD\(\s*"([^"]+)"\s*,\s*\w+\s*,\s*(\w+)\s*\)\s*,`)
	reMethodNoarg = regexp.MustCompile(`^\s*UBUS_METHOD_NOARG\(\s*"([^"]+)"\s*,\s*\w+\s*\)\s*,`)
)

// blobmsgTypeToUBUS 把 C 里的 BLOBMSG_TYPE_* 映射成 `ubus -v list` 打印的类型名。
// 映射表来自实测：原厂输出只出现 String / Integer / Boolean 三种。
// 遇到没登记过的类型一律报错——宁可让测试红，也不要悄悄比对出一个错误结论。
func blobmsgTypeToUBUS(t string) (string, error) {
	switch t {
	case "STRING":
		return "String", nil
	case "INT8", "INT16", "INT32", "INT64", "UINT8", "UINT16", "UINT32", "UINT64":
		return "Integer", nil
	case "BOOL":
		return "Boolean", nil
	case "DOUBLE":
		return "Double", nil
	}
	return "", fmt.Errorf("未登记的 BLOBMSG_TYPE_%s（`ubus -v list` 会怎么打印它？确认后补进映射表）", t)
}

// parseShellContract 从 shell.c 提取「方法名 → 参数字段名 → 类型」。
func parseShellContract(t *testing.T) map[string]map[string]string {
	t.Helper()
	src, err := os.ReadFile(filepath.Join("..", "..", "src", "shell.c"))
	if err != nil {
		t.Fatalf("读取 ../../src/shell.c 失败：%v", err)
	}

	// 1) 先收集所有 policy 数组：名字 → 字段 → 类型
	policies := map[string]map[string]string{}
	var current string
	for _, line := range strings.Split(string(src), "\n") {
		if m := rePolicyStart.FindStringSubmatch(line); m != nil {
			current = m[1]
			policies[current] = map[string]string{}
			continue
		}
		if current == "" {
			continue
		}
		if strings.HasPrefix(line, "};") {
			current = ""
			continue
		}
		if m := rePolicyField.FindStringSubmatch(line); m != nil {
			typ, err := blobmsgTypeToUBUS(m[2])
			if err != nil {
				t.Fatalf("policy %s 字段 %s：%v", current, m[1], err)
			}
			policies[current][m[1]] = typ
		}
	}
	if len(policies) == 0 {
		t.Fatal("没从 shell.c 解析出任何 blobmsg_policy，多半是宏的写法变了，更新解析逻辑")
	}

	// 2) 再收集方法注册表
	out := map[string]map[string]string{}
	for _, line := range strings.Split(string(src), "\n") {
		if m := reMethodNoarg.FindStringSubmatch(line); m != nil {
			out[m[1]] = map[string]string{}
			continue
		}
		m := reMethod.FindStringSubmatch(line)
		if m == nil {
			continue
		}
		name, pol := m[1], m[2]
		fields, ok := policies[pol]
		if !ok {
			t.Fatalf("方法 %s 引用的 policy %s 没在 shell.c 里找到定义", name, pol)
		}
		// 复制一份：多个方法可能共用同一个 policy（如 pol_status），
		// 直接给引用会让后续的差异修改互相污染。
		cp := make(map[string]string, len(fields))
		for k, v := range fields {
			cp[k] = v
		}
		if _, dup := out[name]; dup {
			t.Fatalf("方法 %s 被注册了两次", name)
		}
		out[name] = cp
	}
	if len(out) == 0 {
		t.Fatal("没从 shell.c 解析出任何 UBUS_METHOD，多半是注册表写法变了")
	}
	return out
}

func sortedKeys(m map[string]string) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

// TestShellCoversStockMethods 检查方法集合：不许少、也许多（多的要说明）。
func TestShellCoversStockMethods(t *testing.T) {
	g := loadGolden(t)
	sh := parseShellContract(t)

	var missing []string
	for name := range g.Methods {
		if _, ok := sh[name]; !ok {
			missing = append(missing, name)
		}
	}
	sort.Strings(missing)
	// 少方法 = 某条既有调用链直接 404，属于硬性破坏。
	// 目前已知是齐平的；真的出现缺失就是回归，不做豁免机制（豁免只会让问题静默）。
	if len(missing) > 0 {
		t.Errorf("壳缺少原厂方法 %d 个：%v —— 云端/App 调这些方法会直接失败", len(missing), missing)
	}

	var extra []string
	for name := range sh {
		if _, ok := g.Methods[name]; !ok {
			extra = append(extra, name)
		}
	}
	sort.Strings(extra)
	if len(extra) > 0 {
		t.Logf("壳新增方法（原厂没有，属增强能力）：%v", extra)
	}

	t.Logf("契约方法数：原厂 %d，壳 %d", len(g.Methods), len(sh))
}

// TestShellParameterSchema 逐方法比对参数字段名与类型，并与豁免表双向核对。
func TestShellParameterSchema(t *testing.T) {
	g := loadGolden(t)
	sh := parseShellContract(t)

	// actual[m] = 该方法实际存在的差异；nil 表示无差异
	actual := map[string]*divergence{}
	for name, stockFields := range g.Methods {
		shellFields, ok := sh[name]
		if !ok {
			continue // 由上一个测试报
		}
		d := &divergence{}
		for f, typ := range stockFields {
			st, has := shellFields[f]
			if !has {
				if d.missingOnShell == nil {
					d.missingOnShell = map[string]string{}
				}
				d.missingOnShell[f] = typ
				continue
			}
			if st != typ {
				if d.extraOnShell == nil {
					d.extraOnShell = map[string]string{}
				}
				// 类型不符单独记：借 extraOnShell 的键会混淆语义，所以拼个前缀
				d.extraOnShell["!type:"+f] = fmt.Sprintf("原厂 %s / 壳 %s", typ, st)
			}
		}
		for f := range shellFields {
			if _, has := stockFields[f]; !has {
				if d.extraOnShell == nil {
					d.extraOnShell = map[string]string{}
				}
				d.extraOnShell[f] = shellFields[f]
			}
		}
		if d.missingOnShell != nil || d.extraOnShell != nil {
			actual[name] = d
		}
	}

	// 1) 实际差异必须都在豁免表里，且内容与豁免表完全一致
	for name, d := range actual {
		allowed, ok := knownDivergences[name]
		if !ok {
			t.Errorf("%s：未登记的契约差异（缺参 %v，多参/类型 %v）——"+
				"确认是有意变更后登记进 knownDivergences 并写明理由",
				name, d.missingOnShell, d.extraOnShell)
			continue
		}
		if !sameMap(d.missingOnShell, allowed.missingOnShell) {
			t.Errorf("%s：实际缺失字段 %v 与豁免表登记 %v 不符",
				name, d.missingOnShell, allowed.missingOnShell)
		}
		if !sameMap(d.extraOnShell, allowed.extraOnShell) {
			t.Errorf("%s：实际多出字段/类型差异 %v 与豁免表登记 %v 不符",
				name, d.extraOnShell, allowed.extraOnShell)
		}
		if allowed.reason == "" {
			t.Errorf("%s：豁免没写 reason，看不出为什么允许", name)
		}
	}

	// 2) 反向核对：豁免表里登记的差异必须真实存在，否则该条已过期
	for name, allowed := range knownDivergences {
		d, ok := actual[name]
		if !ok {
			t.Errorf("knownDivergences 里登记了 %s 的差异，但实际已无差异——"+
				"说明偏差已修复，请把这条豁免删掉：%s", name, allowed.reason)
			continue
		}
		if !sameMap(d.missingOnShell, allowed.missingOnShell) {
			t.Errorf("%s：豁免表登记的缺参 %v 与实际 %v 不一致",
				name, allowed.missingOnShell, d.missingOnShell)
		}
	}

	if len(actual) == 0 && len(knownDivergences) == 0 {
		t.Logf("全部 %d 个方法的参数字段名与类型与原厂完全一致", len(g.Methods))
	}
}

func sameMap(a, b map[string]string) bool {
	if len(a) == 0 && len(b) == 0 {
		return true
	}
	if len(a) != len(b) {
		return false
	}
	for k, v := range a {
		if b[k] != v {
			return false
		}
	}
	return true
}

// TestGoldenSelfCheck 防基线文件本身坏掉：类型必须是已知的三种之一。
func TestGoldenSelfCheck(t *testing.T) {
	g := loadGolden(t)
	known := map[string]bool{"String": true, "Integer": true, "Boolean": true, "Double": true}
	total := 0
	for name, fields := range g.Methods {
		for f, typ := range fields {
			total++
			if !known[typ] {
				t.Errorf("基线里 %s.%s 的类型 %q 不在已知集合，抓取或转换环节可能出错", name, f, typ)
			}
		}
	}
	t.Logf("基线字段总数 %d，方法数 %d（来源 %v）", total, len(g.Methods), g.Meta["captured_at"])
}
