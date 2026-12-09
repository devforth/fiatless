// Package destination decides which addresses a webhook may reach; apart, as httpclient's tests import webhooks.
package destination

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/netip"
	"slices"
	"sync/atomic"

	"gorm.io/gorm"

	"github.com/devforth/fiatless/application/backend/pkg/httpclient"
)

// Prefilled when the block first goes off; its ranges hold fd00:ec2::254, fd00:ec2::23 and 100.100.100.200, which they
// never admit.
var DefaultAllowlist = []netip.Prefix{
	netip.MustParsePrefix("10.0.0.0/8"),
	netip.MustParsePrefix("172.16.0.0/12"),
	netip.MustParsePrefix("192.168.0.0/16"),
	netip.MustParsePrefix("127.0.0.0/8"),
	netip.MustParsePrefix("::1/128"),
	netip.MustParsePrefix("fc00::/7"),
	netip.MustParsePrefix("100.64.0.0/10"),
}

const MaxAllowlist = 100

var ErrRefused = errors.New("the webhook endpoint's address is not public and the private-address setting does " +
	"not admit it")

// Blocked, public addresses only; off, also exactly the allowlist's, with no hidden list either way.
type PrivateAddresses struct {
	Block     bool
	Allowlist []netip.Prefix
}

// Cloud metadata and credential services (owner 11-25; AWS ECS and EKS Pod Identity beside them): refused while
// blocked, Azure's public-space one too, and off, admitted only by an entry naming the address, never by a range.
var metadataAddresses = []netip.Addr{
	netip.MustParseAddr("169.254.169.254"),
	netip.MustParseAddr("169.254.170.2"),
	netip.MustParseAddr("169.254.170.23"),
	netip.MustParseAddr("fd00:ec2::254"),
	netip.MustParseAddr("fd00:ec2::23"),
	netip.MustParseAddr("100.100.100.200"),
	netip.MustParseAddr("168.63.129.16"),
}

func (s PrivateAddresses) Admits(address netip.Addr) bool {
	address = address.Unmap()
	if slices.Contains(metadataAddresses, address) {
		return !s.Block && slices.Contains(s.Allowlist, netip.PrefixFrom(address, address.BitLen()))
	}
	if httpclient.IsPublicEndpointIP(address.AsSlice()) {
		return true
	}
	return !s.Block && slices.ContainsFunc(s.Allowlist, func(prefix netip.Prefix) bool { return prefix.Contains(address) })
}

func (s PrivateAddresses) AllowlistText() []string {
	entries := make([]string, 0, len(s.Allowlist))
	for _, prefix := range s.Allowlist {
		entries = append(entries, prefix.String())
	}
	return entries
}

// Addresses and CIDR ranges as an operator writes them; duplicates collapse.
func ParseAllowlist(entries []string) ([]netip.Prefix, error) {
	if len(entries) > MaxAllowlist {
		return nil, fmt.Errorf("the allowlist holds at most %d entries", MaxAllowlist)
	}
	allowlist := make([]netip.Prefix, 0, len(entries))
	for _, entry := range entries {
		prefix, err := netip.ParsePrefix(entry)
		if address, notAddress := netip.ParseAddr(entry); notAddress == nil && address.Zone() == "" {
			prefix, err = netip.PrefixFrom(address, address.BitLen()), nil
		}
		switch {
		case err != nil:
			return nil, fmt.Errorf("%q is not an IP address or CIDR range", entry)
		// A dialled address is compared unmapped, so a mapped range would never admit one.
		case prefix.Addr().Is4In6():
			return nil, fmt.Errorf("write %q in its IPv4 form", entry)
		case prefix != prefix.Masked():
			return nil, fmt.Errorf("%q sets bits past its mask; write %s, or the one address", entry, prefix.Masked())
		}
		if !slices.Contains(allowlist, prefix) {
			allowlist = append(allowlist, prefix)
		}
	}
	return allowlist, nil
}

// No row is the default: blocked, with DefaultAllowlist ready for when an operator turns it off.
func Load(ctx context.Context, db *gorm.DB) (PrivateAddresses, error) {
	var rows []struct {
		Block     bool   `gorm:"column:block_private_addresses"`
		Allowlist string `gorm:"column:allowlist"`
	}
	if err := db.WithContext(ctx).Raw(`
		SELECT block_private_addresses, to_json(allowlist)::text AS allowlist FROM webhook_private_addresses
	`).Scan(&rows).Error; err != nil {
		return PrivateAddresses{}, fmt.Errorf("read the webhook private-address setting: %w", err)
	}
	if len(rows) == 0 {
		return PrivateAddresses{Block: true, Allowlist: slices.Clone(DefaultAllowlist)}, nil
	}
	var entries []string
	if err := json.Unmarshal([]byte(rows[0].Allowlist), &entries); err != nil {
		return PrivateAddresses{}, fmt.Errorf("decode the webhook private-address allowlist: %w", err)
	}
	allowlist, err := ParseAllowlist(entries)
	if err != nil {
		return PrivateAddresses{}, fmt.Errorf("read the webhook private-address allowlist: %w", err)
	}
	return PrivateAddresses{Block: rows[0].Block, Allowlist: allowlist}, nil
}

// For a restricted transport with AllowPrivate, which resolves each name and dials its addresses here as literals.
type Dialer struct {
	setting atomic.Pointer[PrivateAddresses]
	connect httpclient.DialContextFunc
}

func NewDialer() *Dialer {
	dialer := &Dialer{connect: httpclient.NewTransport().DialContext}
	dialer.setting.Store(&PrivateAddresses{Block: true})
	return dialer
}

// A name is never dialled here: only the literal a DNS answer gave is, so a rebinding name meets the setting too.
func (d *Dialer) DialContext(ctx context.Context, network, address string) (net.Conn, error) {
	host, _, err := net.SplitHostPort(address)
	if err != nil {
		return nil, ErrRefused
	}
	ip, err := netip.ParseAddr(host)
	if err != nil || !d.setting.Load().Admits(ip) {
		return nil, ErrRefused
	}
	conn, err := d.connect(ctx, network, address)
	if err != nil {
		return nil, err
	}
	return admittedConn{Conn: conn, address: ip, setting: &d.setting}, nil
}

// Each write meets the current setting, so a pooled or late-dialled connection sends a refused address nothing.
type admittedConn struct {
	net.Conn
	address netip.Addr
	setting *atomic.Pointer[PrivateAddresses]
}

func (c admittedConn) Write(b []byte) (int, error) {
	if !c.setting.Load().Admits(c.address) {
		return 0, ErrRefused
	}
	return c.Conn.Write(b)
}

// Before each pass, with no delivery in flight: the pass dials and writes under the setting as it reads now.
func (d *Dialer) Refresh(ctx context.Context, db *gorm.DB) error {
	setting, err := Load(ctx, db)
	if err != nil {
		return err
	}
	d.setting.Store(&setting)
	return nil
}
