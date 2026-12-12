package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestScanZkapiFundingLines(t *testing.T) {
	// Lines taken verbatim from zkapi-clientd's funding-wait output
	// (lifecycle.go / payment_quote.go).
	info := &DepositInfo{}
	ready := false
	lines := []string{
		"No open private note. Funding address on Ethereum Sepolia (test network): 0x67eB750D9C0d63A99684ac3F3E65f0c610276993",
		"Recommended minimum: max(3 × $6 query cap converted at the current ETH price, 10 × estimated deposit gas, the vault's minimum deposit). Minimum spending balance: 0.0052 ETH; network fees are extra.",
		"serve will deposit the available ETH minus the quoted network fee allowance once funded. Ctrl+C stops waiting and preserves recovery records.",
	}
	for _, line := range lines {
		scanFundingLine(line, info, &ready)
	}
	if info.Network != "Ethereum Sepolia (test network)" {
		t.Fatalf("network = %q", info.Network)
	}
	if info.Address != "0x67eB750D9C0d63A99684ac3F3E65f0c610276993" {
		t.Fatalf("address = %q", info.Address)
	}
	if info.Amount != "0.0052 ETH" {
		t.Fatalf("amount = %q", info.Amount)
	}
	if ready {
		t.Fatal("ready must not be set by funding lines")
	}
	scanFundingLine("Private balance: 0.005000000 ETH.", info, &ready)
	scanFundingLine("Ready for inference.", info, &ready)
	if !ready {
		t.Fatal("ready must be set by the balance/ready lines")
	}
}

func TestScanShadenetFundingLines(t *testing.T) {
	// Lines taken verbatim from shadenet's register-member output
	// (register.rs).
	info := &DepositInfo{}
	ready := false
	if _, update := scanFundingLine("Send 0.012 to 0xD710F337B74E5a40993f3eaDF8396cE32CfCa251 (Sepolia).", info, &ready); !update {
		t.Fatal("send line must produce an update")
	}
	if info.Amount != "0.012" || info.Address != "0xD710F337B74E5a40993f3eaDF8396cE32CfCa251" || info.Network != "Sepolia" {
		t.Fatalf("parsed %+v", info)
	}
	scanFundingLine("funded: 1.01 Sepolia ETH covers the bond and gas reserve; staking.", info, &ready)
	if !ready {
		t.Fatal("staking line must set ready")
	}
	ready = false
	scanFundingLine("member is already staked; nothing to do.", info, &ready)
	if !ready {
		t.Fatal("already-staked line must set ready")
	}
}

func TestScanMainnetLabels(t *testing.T) {
	info := &DepositInfo{}
	ready := false
	scanFundingLine("No open private note. Funding address on Ethereum Mainnet: 0x67eB750D9C0d63A99684ac3F3E65f0c610276993", info, &ready)
	if info.Network != "Ethereum Mainnet" {
		t.Fatalf("network = %q", info.Network)
	}
	scanFundingLine("Send 0.05 to 0xD710F337B74E5a40993f3eaDF8396cE32CfCa251 (Ethereum mainnet).", info, &ready)
	if info.Network != "Ethereum mainnet" {
		t.Fatalf("shadenet network = %q", info.Network)
	}
}

func TestConfigSaveLoadRedact(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "cfg.json")
	os.Setenv("LUNARPROXY_CONFIG", path)
	defer os.Unsetenv("LUNARPROXY_CONFIG")

	cfg := &Config{Listen: "127.0.0.1:8790", Transport: "shadenet", ShadenetAddr: "127.0.0.1:9403", ShadenetToken: "sekrit-token-123"}
	if err := cfg.save(path); err != nil {
		t.Fatal(err)
	}
	st, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if st.Mode().Perm() != 0o600 {
		t.Fatalf("config perms = %v, want 0600", st.Mode().Perm())
	}
	loaded, _, err := loadConfig()
	if err != nil {
		t.Fatal(err)
	}
	if loaded.ShadenetToken != "sekrit-token-123" {
		t.Fatal("token round-trip failed")
	}
	if r := redactToken(loaded.ShadenetToken); strings.Contains(r, "sekrit-token-123") {
		t.Fatalf("redaction leaked the token: %q", r)
	}
}

func TestTokenFromFile(t *testing.T) {
	dir := t.TempDir()
	tokenPath := filepath.Join(dir, "proxy-token")
	if err := os.WriteFile(tokenPath, []byte("file-token-42\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg := &Config{ShadenetTokenFile: tokenPath}
	token, err := cfg.resolveToken("")
	if err != nil {
		t.Fatal(err)
	}
	if token != "file-token-42" {
		t.Fatalf("token = %q", token)
	}
	token, err = cfg.resolveToken("@" + tokenPath)
	if err != nil || token != "file-token-42" {
		t.Fatalf("@file resolution failed: %q %v", token, err)
	}
}
