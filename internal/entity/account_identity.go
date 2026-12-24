package entity

import "strings"

// WalletAddresses is the addresses an account names, as they are written.
func (a *Account) WalletAddresses() []string {
	addresses := splitAddresses(a.Data["addresses"])
	if len(addresses) == 0 {
		if single := strings.TrimSpace(a.Data["address"]); single != "" {
			addresses = []string{single}
		}
	}
	return addresses
}

// splitAddresses reads the comma- or space-separated address list an account
// may carry instead of a single address. Unlike splitChains there is no default:
// an absent list means the account uses the single-address form.
func splitAddresses(raw string) []string {
	parts := strings.FieldsFunc(raw, func(r rune) bool { return r == ',' || r == ' ' })
	result := make([]string, 0, len(parts))
	for _, p := range parts {
		if p = strings.TrimSpace(p); p != "" {
			result = append(result, p)
		}
	}
	return result
}

// SourceIdentities names what outside the system the account reads: its wallet
// addresses, or its account at a broker. Two accounts with one in common hold
// the same money. Empty when nothing in the account tells, as for an exchange
// key or a manual account.
//
// shortcut: one address written in two encodings (a TON friendly form and the
// raw one) reads as two; decode per chain if members are seen doing that.
func (a *Account) SourceIdentities() []string {
	var out []string
	switch a.Type {
	case AccountTypeWallet:
		for _, address := range a.WalletAddresses() {
			out = append(out, "wallet:"+strings.ToLower(address))
		}
	case AccountTypeBroker:
		if id := strings.TrimSpace(a.Data[BrokerAccountDataKey]); id != "" {
			out = append(out, "broker:"+strings.ToLower(strings.TrimSpace(a.Data["provider"]))+":"+id)
		}
	}
	return out
}
