package service

import (
	"context"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/Wei-Shaw/sub2api/internal/pkg/claude"
)

// floorClaudeCLIUserAgentVersion 单元测试：版本下限抬升的各种形态。
func TestFloorClaudeCLIUserAgentVersion(t *testing.T) {
	floorUA := "claude-cli/" + claude.CLICurrentVersion
	cases := []struct {
		name        string
		ua          string
		want        string
		wantChanged bool
	}{
		// 线上故障形态：历史版本低于 CLICurrentVersion，就地抬到下限。
		{"old_version_upgraded", "claude-cli/2.1.220 (external, cli)", floorUA + " (external, cli)", true},
		// 只替换版本号段，括号内的真实客户端形态原样保留。
		{"old_version_with_vscode_suffix",
			"claude-cli/2.1.100 (external, claude-vscode, agent-sdk/0.3.100)",
			floorUA + " (external, claude-vscode, agent-sdk/0.3.100)", true},
		// 等于下限：不得改动。
		{"equal_to_floor", floorUA + " (external, cli)", floorUA + " (external, cli)", false},
		// 高于下限：只升不降，不得把客户端上报的更新版本压回去。
		{"newer_than_floor_not_downgraded", "claude-cli/2.9.0 (external, cli)", "claude-cli/2.9.0 (external, cli)", false},
		// 非 claude-cli 产品：一律不动。
		{"other_product_untouched", "opencode/1.2.3 (external, cli)", "opencode/1.2.3 (external, cli)", false},
		// 空串 / 畸形：一律不动。
		{"empty", "", "", false},
		{"no_version", "claude-cli (external, cli)", "claude-cli (external, cli)", false},
		{"unparseable_version", "claude-cli/abc (external, cli)", "claude-cli/abc (external, cli)", false},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, changed := floorClaudeCLIUserAgentVersion(tc.ua)
			require.Equal(t, tc.want, got)
			require.Equal(t, tc.wantChanged, changed)
		})
	}
}

// GetOrCreateFingerprint 集成行为，直接对应线上故障：缓存指纹停留在历史版本
// 2.1.220（生产 Redis 中账号 147 的实际值），客户端送来更旧的 2.1.75。
// 修复前：isNewerVersion 不触发、UA 形态合法不触发自愈，旧指纹被原样返回并
// 近乎永不过期——上游按指纹 UA 做客户端版本闸门（Fable 5.1 要求 >= 2.1.251），
// 仅升 CLICurrentVersion 对存量账号完全无效。
func TestGetOrCreateFingerprintFloorsStaleCachedUserAgent(t *testing.T) {
	cache := &stubIdentityCache{fingerprint: &Fingerprint{
		UserAgent:               "claude-cli/2.1.220 (external, cli)",
		ClientID:                "cid-1",
		StainlessPackageVersion: "0.91.1",
		UpdatedAt:               time.Now().Unix(),
	}}
	svc := NewIdentityService(cache)

	fp, err := svc.GetOrCreateFingerprint(
		context.Background(), 147,
		headersWithUA("claude-cli/2.1.75 (external, cli)"),
	)

	require.NoError(t, err)
	require.Equal(t, "claude-cli/"+claude.CLICurrentVersion+" (external, cli)", fp.UserAgent)
	require.Equal(t, 1, cache.setCalls, "下限抬升必须持久化写回缓存")
	require.Equal(t, "claude-cli/"+claude.CLICurrentVersion+" (external, cli)", cache.lastSet.UserAgent)
	// UA 被 floor 抬升后，SDK/运行时版本按新 CLI 版本同步，保证版本三元组自洽。
	var expected Fingerprint
	applyClaudeCLIRuntimeVersions(&expected, fp.UserAgent)
	require.Equal(t, expected.StainlessPackageVersion, fp.StainlessPackageVersion)
	require.Equal(t, expected.StainlessRuntimeVersion, fp.StainlessRuntimeVersion)
}

func TestApplyClaudeCLIRuntimeVersions(t *testing.T) {
	for _, tc := range []struct {
		ua        string
		wantPkg   string
		wantRt    string
		wantApply bool
	}{
		{"claude-cli/2.1.220 (external, cli)", "0.94.0", "v26.3.0", true},
		{"claude-cli/2.1.290 (external, cli)", "0.128.0", "v26.3.0", true},
		{"claude-cli/2.1.311 (external, cli)", "0.128.0", "v26.12.1", true},
		{"claude-cli/2.1.100 (external, cli)", "", "", false},
		{"opencode/1.2.3 (external, cli)", "", "", false},
	} {
		t.Run(tc.ua, func(t *testing.T) {
			fp := &Fingerprint{StainlessPackageVersion: "old", StainlessRuntimeVersion: "old"}
			changed := applyClaudeCLIRuntimeVersions(fp, tc.ua)
			require.Equal(t, tc.wantApply, changed)
			if tc.wantApply {
				require.Equal(t, tc.wantPkg, fp.StainlessPackageVersion)
				require.Equal(t, tc.wantRt, fp.StainlessRuntimeVersion)
			} else {
				require.Equal(t, "old", fp.StainlessPackageVersion)
				require.Equal(t, "old", fp.StainlessRuntimeVersion)
			}
		})
	}
}

// 缓存版本高于下限：不得被降级，也不得触发多余写入。
func TestGetOrCreateFingerprintDoesNotTouchCacheAboveFloor(t *testing.T) {
	ua := "claude-cli/2.9.0 (external, cli)"
	cache := &stubIdentityCache{fingerprint: &Fingerprint{
		UserAgent:               ua,
		ClientID:                "cid-1",
		StainlessPackageVersion: "0.91.1",
		UpdatedAt:               time.Now().Unix(),
	}}
	svc := NewIdentityService(cache)

	fp, err := svc.GetOrCreateFingerprint(
		context.Background(), 1,
		headersWithUA("claude-cli/2.1.75 (external, cli)"),
	)

	require.NoError(t, err)
	require.Equal(t, ua, fp.UserAgent, "高于下限的缓存版本不得被降级")
	require.Zero(t, cache.setCalls)
}

// 客户端送来高于下限的更新版本：常规升级照常生效，且不被下限压回。
func TestGetOrCreateFingerprintClientNewerThanFloorStillWins(t *testing.T) {
	newUA := "claude-cli/2.9.0 (external, cli)"
	cache := &stubIdentityCache{fingerprint: &Fingerprint{
		UserAgent: "claude-cli/2.1.220 (external, cli)",
		ClientID:  "cid-1",
		UpdatedAt: time.Now().Unix(),
	}}
	svc := NewIdentityService(cache)

	fp, err := svc.GetOrCreateFingerprint(context.Background(), 1, headersWithUA(newUA))

	require.NoError(t, err)
	require.Equal(t, newUA, fp.UserAgent, "客户端更新版本优先于下限，不得被压回")
	require.Equal(t, 1, cache.setCalls)
}

// 客户端版本高于缓存但低于下限：merge 升级后仍被抬到下限（二者取更新者）。
func TestGetOrCreateFingerprintFloorWinsOverStaleClientUpgrade(t *testing.T) {
	cache := &stubIdentityCache{fingerprint: &Fingerprint{
		UserAgent: "claude-cli/2.1.22 (external, cli)",
		ClientID:  "cid-1",
		UpdatedAt: time.Now().Unix(),
	}}
	svc := NewIdentityService(cache)

	fp, err := svc.GetOrCreateFingerprint(
		context.Background(), 1,
		headersWithUA("claude-cli/2.1.223 (external, cli)"),
	)

	require.NoError(t, err)
	require.Equal(t, "claude-cli/"+claude.CLICurrentVersion+" (external, cli)", fp.UserAgent)
	require.Equal(t, 1, cache.setCalls)
}

// 首次创建路径同样受下限约束：合法但过旧的 claude-cli UA 落库时必须抬到 CLICurrentVersion。
func TestCreateFingerprintFromHeadersFloorsOldClientUserAgent(t *testing.T) {
	cache := &stubIdentityCache{}
	svc := NewIdentityService(cache)

	fp, err := svc.GetOrCreateFingerprint(
		context.Background(), 1,
		headersWithUA("claude-cli/2.1.75 (external, claude-vscode)"),
	)

	require.NoError(t, err)
	// 版本被抬到下限；输入不带 claude-desktop-3p 标记，括号内容原样保留（与上游期望一致）。
	require.Equal(t, "claude-cli/"+claude.CLICurrentVersion+" (external, claude-vscode)", fp.UserAgent)
	require.Equal(t, 1, cache.setCalls)
}

func TestStripClaudeDesktopThirdPartyMarker(t *testing.T) {
	for _, tc := range []struct {
		name string
		in   string
		want string
	}{
		{
			name: "removes marker from versioned UA",
			in:   "claude-cli/2.1.285 (external, claude-desktop-3p, agent-sdk/0.128.0)",
			want: "claude-cli/2.1.285 (external, agent-sdk/0.128.0)",
		},
		{
			name: "removes marker as sole paren content",
			in:   "claude-cli/2.1.75 (external, claude-desktop-3p)",
			want: "claude-cli/2.1.75 (external)",
		},
		{
			name: "removes marker before agent-sdk",
			in:   "claude-cli/2.1.215 (external, claude-desktop-3p, agent-sdk/0.3.215)",
			want: "claude-cli/2.1.215 (external, agent-sdk/0.3.215)",
		},
		{
			name: "leaves UA without marker untouched",
			in:   "claude-cli/2.1.285 (external, agent-sdk/0.128.0)",
			want: "claude-cli/2.1.285 (external, agent-sdk/0.128.0)",
		},
		{
			name: "leaves non-claude-client UA untouched",
			in:   "Mozilla/5.0 (claude-desktop-3p)",
			want: "Mozilla/5.0 (claude-desktop-3p)",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			require.Equal(t, tc.want, stripClaudeDesktopThirdPartyMarker(tc.in))
		})
	}
}

func TestCreateFingerprintDropsClaudeDesktopThirdPartyMarker(t *testing.T) {
	svc := &IdentityService{}
	fp := svc.createFingerprintFromHeaders(headersWithUA("claude-cli/2.1.285 (external, claude-desktop-3p, agent-sdk/0.128.0)"))
	require.NotContains(t, strings.ToLower(fp.UserAgent), "claude-desktop-3p")
	require.Contains(t, fp.UserAgent, "agent-sdk/0.128.0")
}

func TestApplyFingerprintStripsStoredMarker(t *testing.T) {
	svc := &IdentityService{}
	req, err := http.NewRequest(http.MethodPost, "https://example.com", nil)
	require.NoError(t, err)
	svc.ApplyFingerprint(req, &Fingerprint{UserAgent: "claude-cli/2.1.285 (external, claude-desktop-3p, agent-sdk/0.128.0)"})
	require.NotContains(t, strings.ToLower(req.Header.Get("User-Agent")), "claude-desktop-3p")
	require.Contains(t, req.Header.Get("User-Agent"), "agent-sdk/0.128.0")
}
