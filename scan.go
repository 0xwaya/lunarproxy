package main

import (
	"fmt"
	"regexp"
	"strings"
)

// DepositInfo is what a uniform deposit banner needs. It comes from parsing
// the child daemons' own output, so the displayed network label is always the
// chain's own wording (mainnet vs sepolia is never guessed).
type DepositInfo struct {
	Network string // e.g. "Ethereum Sepolia (test network)" or "Sepolia"
	Address string // 0x…
	Amount  string // human-readable, e.g. "0.012" ETH ("" while unknown)
	Balance string // private balance, e.g. "1.435" ETH ("" while unknown)
}

var (
	zkapiAddressLine = regexp.MustCompile(`^No open private note\. Funding address on (.+): (0x[0-9a-fA-F]{40})\s*$`)
	zkapiMinimumLine = regexp.MustCompile(`Minimum spending balance: ([0-9.]+) ETH`)
	zkapiBalanceLine = regexp.MustCompile(`^Private balance: ([0-9.]+) ETH\.`)
	zkapiReadyLine   = regexp.MustCompile(`^Ready for inference\.$`)

	shadenetSendLine = regexp.MustCompile(`^Send (\S+) to (0x[0-9a-fA-F]{40}) \(([^)]+)\)\.\s*$`)
	shadenetStaking  = regexp.MustCompile(`^funded: .* staking\.$`)
	shadenetStaked   = regexp.MustCompile(`member is already staked`)
)

// scanFundingLine inspects one child-output line and updates the deposit
// state. ok reports whether a banner-worthy update was produced.
func scanFundingLine(line string, info *DepositInfo, ready *bool) (DepositInfo, bool) {
	trimmed := strings.TrimRight(line, "\r")
	if m := zkapiAddressLine.FindStringSubmatch(trimmed); m != nil {
		info.Network, info.Address = m[1], m[2]
		return *info, true
	}
	if m := zkapiMinimumLine.FindStringSubmatch(trimmed); m != nil {
		info.Amount = m[1] + " ETH"
		return *info, true
	}
	if m := shadenetSendLine.FindStringSubmatch(trimmed); m != nil {
		info.Amount, info.Address, info.Network = m[1], m[2], m[3]
		return *info, true
	}
	if m := zkapiBalanceLine.FindStringSubmatch(trimmed); m != nil {
		info.Balance = m[1] + " ETH"
		*ready = true
		return *info, false
	}
	if zkapiReadyLine.MatchString(trimmed) || shadenetStaking.MatchString(trimmed) ||
		shadenetStaked.MatchString(trimmed) {
		*ready = true
		return *info, false
	}
	return *info, false
}

func printDepositBanner(kind string, info DepositInfo) {
	fmt.Printf("== lunarproxy deposit: %s ==\n", kind)
	if info.Network != "" {
		fmt.Printf("  network: %s\n", info.Network)
	}
	if info.Address != "" {
		fmt.Printf("  address: %s\n", info.Address)
	}
	if info.Amount != "" {
		fmt.Printf("  minimum: %s\n", info.Amount)
	}
}
