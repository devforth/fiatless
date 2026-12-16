package destination

import (
	"net/netip"
	"slices"
	"strings"
	"testing"
)

// The allowlist is the only authority: nothing private passes the block, and off, exactly what it lists passes; a cloud
// metadata address, Azure's public-space one included, passes only when the list names it by itself.
func TestOnlyTheAllowlistAdmitsAPrivateAddress(t *testing.T) {
	metadata := []string{"169.254.169.254", "169.254.170.2", "169.254.170.23", "fd00:ec2::254", "fd00:ec2::23",
		"100.100.100.200", "168.63.129.16", "::ffff:169.254.169.254", "::ffff:100.100.100.200", "::ffff:168.63.129.16"}
	private := append([]string{"10.0.0.1", "127.0.0.1", "::1", "192.168.1.5", "172.16.0.9", "::ffff:10.0.0.1", "fe80::1",
		"100.100.100.201", "fd00:ec2::253", "169.254.169.253"}, metadata...)
	public := []string{"8.8.8.8", "2606:4700:4700::1111", "::ffff:8.8.8.8", "168.63.129.17"}
	prefixes := func(entries ...string) []netip.Prefix {
		allowlist, err := ParseAllowlist(entries)
		if err != nil {
			t.Fatal(err)
		}
		return allowlist
	}
	for _, tc := range []struct {
		name    string
		setting PrivateAddresses
		admits  []string
	}{
		{"blocked, with the default list kept", PrivateAddresses{Block: true, Allowlist: DefaultAllowlist}, nil},
		{"blocked, with every metadata address listed", PrivateAddresses{Block: true, Allowlist: prefixes(
			"169.254.169.254", "169.254.170.2", "169.254.170.23", "fd00:ec2::254", "fd00:ec2::23", "100.100.100.200",
			"168.63.129.16")}, nil},
		{"off with an empty list", PrivateAddresses{}, nil},
		{"off with the default list", PrivateAddresses{Allowlist: DefaultAllowlist}, []string{"10.0.0.1",
			"127.0.0.1", "::1", "192.168.1.5", "172.16.0.9", "::ffff:10.0.0.1", "100.100.100.201", "fd00:ec2::253"}},
		{"off with ranges around every metadata address", PrivateAddresses{Allowlist: prefixes(
			"169.254.0.0/16", "fd00::/8", "100.64.0.0/10", "168.63.0.0/16")}, []string{"100.100.100.201",
			"fd00:ec2::253", "169.254.169.253"}},
		{"off with the metadata addresses by themselves", PrivateAddresses{Allowlist: prefixes(
			"169.254.169.254/32", "169.254.170.2", "169.254.170.23", "fd00:ec2::254", "fd00:ec2::23/128", "100.100.100.200",
			"168.63.129.16")}, metadata},
	} {
		for _, address := range append(slices.Clone(private), public...) {
			want := slices.Contains(tc.admits, address) || slices.Contains(public, address)
			if got := tc.setting.Admits(netip.MustParseAddr(address)); got != want {
				t.Errorf("%s: %s admitted %t, want %t", tc.name, address, got, want)
			}
		}
	}
}

func TestAnAllowlistIsReadAsAnOperatorWritesIt(t *testing.T) {
	allowlist, err := ParseAllowlist([]string{"10.0.0.5", "fd00::5", "10.0.0.0/8", "10.0.0.5/32", "0.0.0.0/0"})
	if want := []string{"10.0.0.5/32", "fd00::5/128", "10.0.0.0/8", "0.0.0.0/0"}; err != nil ||
		!slices.Equal(PrivateAddresses{Allowlist: allowlist}.AllowlistText(), want) {
		t.Fatalf("the allowlist read as %v, %v; want %v", allowlist, err, want)
	}
	for entry, refusal := range map[string]string{
		"10.1.2.3/8": "sets bits past its mask", "::ffff:10.0.0.1": "IPv4 form", "fe80::1%eth0": "not an IP address",
		"merchant.example": "not an IP address", "": "not an IP address", "10.0.0.0/33": "not an IP address",
	} {
		if _, err := ParseAllowlist([]string{entry}); err == nil || !strings.Contains(err.Error(), refusal) {
			t.Errorf("%q: %v, want a refusal saying %q", entry, err, refusal)
		}
	}
	// As the merchant API, a refusal quotes at most 100 characters of what it was sent.
	long := strings.Repeat("e", 512<<10)
	if _, err := ParseAllowlist([]string{long}); err == nil ||
		err.Error() != `"`+long[:100]+`" is not an IP address or CIDR range` {
		t.Errorf("a 512 KiB entry: %.200v, want its first 100 characters quoted", err)
	}
	tooMany := make([]string, MaxAllowlist+1)
	for index := range tooMany {
		tooMany[index] = netip.AddrFrom4([4]byte{10, 0, byte(index >> 8), byte(index)}).String()
	}
	if _, err := ParseAllowlist(tooMany); err == nil || !strings.Contains(err.Error(), "at most 100") {
		t.Fatalf("101 entries: %v, want the bound named", err)
	}
	if _, err := ParseAllowlist(tooMany[:MaxAllowlist]); err != nil {
		t.Fatalf("100 entries: %v", err)
	}
}
