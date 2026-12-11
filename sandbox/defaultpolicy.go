package sandbox

import (
	"context"
	"fmt"
	"net/netip"
	"net/url"
	"path/filepath"
	"slices"
	"strings"
)

// DefaultPolicy is the conservative Policy agentloop's Loop installs when
// Config.Policy is nil: side-effecting primitives need a person's approval
// unless explicitly granted, and fetch/http/browser navigation may not reach
// private address ranges without one. The zero value is the safe default; a
// caller states its grants:
//
//	sandbox.DefaultPolicy{
//	    AllowTools:       []string{"sendEmail"},
//	    URLAllowPrefixes: []string{"https://api.example.com/"},
//	}
//
// A caller that truly wants fail-open passes AllowAll.
type DefaultPolicy struct {
	// AllowTools grants side-effecting function names ("sendEmail",
	// "secret"). Empty means all of them need approval. An MCP tool is
	// "mcp.<server>.<tool>"; "mcp.<server>.*" grants every tool of one
	// server.
	AllowTools []string

	// URLAllowPrefixes is the outbound allowlist for fetch/http and for
	// browser navigation, matched by prefix.
	// Empty means public URLs are allowed; non-empty means only matching
	// URLs are, and any other asks. An explicit prefix also overrides
	// the private-network denial — listing an internal URL is a
	// conscious decision.
	URLAllowPrefixes []string

	// AllowCommands grants exec() for these command basenames, e.g.
	// {"go", "git"}. It is checked before AllowTools, so a caller can
	// permit a few known tools without granting exec() outright — which
	// is the difference between "this agent may run the build" and "this
	// agent may run anything".
	//
	// Matching is on the basename alone: listing "git" allows any git
	// invocation, with any arguments. That is a real grant, not a narrow
	// one, and it is worth being deliberate about which names go here.
	AllowCommands []string

	// AllowPrivateNetworks disables the deny-by-default for loopback,
	// RFC-1918/ULA, link-local, and *.localhost/*.local/*.internal
	// targets. Leave false outside local development.
	AllowPrivateNetworks bool
}

// Decide implements Policy by the call's Class, not by a list of names, so a
// pack that adds a function is covered the day it is added:
//
//   - Read and Compute are allowed. A read confined to what the user pointed
//     the agent at is not worth a prompt each, which in practice trains people
//     to approve without reading. The one exception is "secret", a read whose
//     whole point is material the run was not handed.
//   - Write needs a grant in AllowTools, else a person's approval.
//   - External is matched against the URL rules below.
//   - Irreversible is exec (AllowCommands, then AllowTools), an MCP tool
//     (AllowTools by name or "mcp.<server>.*"), or anything else AllowTools
//     names.
//
// What is not allowed is Approve, not Deny: whether to ask a person is the
// host's to decide, and without one the reason reaches the script unchanged.
func (p DefaultPolicy) Decide(_ context.Context, c Call) Decision {
	granted := slices.Contains(p.AllowTools, c.Name)
	command := ""
	if len(c.Targets) > 0 {
		command = filepath.Base(c.Targets[0])
	}
	switch c.Class {
	case Read, Compute:
		if c.Name == "secret" && !granted {
			return Approve(p.refusalFor(c.Name, command))
		}
	case Write:
		if !granted {
			return Approve(p.refusalFor(c.Name, command))
		}
	case External:
		return p.decideURLs(c)
	case Irreversible:
		switch {
		case c.Name == "exec" && command != "" && slices.Contains(p.AllowCommands, command):
		case strings.HasPrefix(c.Name, "mcp."):
			if !p.mcpGranted(c.Name) {
				return Approve(c.Name + " is not permitted in this run, so the tool was not called. " +
					"Use the read-only tools and the other functions, and say plainly what you could not do.")
			}
		case !granted:
			return Approve(p.refusalFor(c.Name, command))
		}
	}
	return Allow()
}

// mcpGranted reports whether AllowTools names an MCP tool, exactly or by its
// server.
//
// The wildcard is for MCP names only — it is not a general glob, so "*" or
// "exec.*" in AllowTools still means nothing.
func (p DefaultPolicy) mcpGranted(toolName string) bool {
	for _, grant := range p.AllowTools {
		if grant == toolName {
			return true
		}
		if prefix, ok := strings.CutSuffix(grant, "*"); ok && strings.HasPrefix(prefix, "mcp.") && prefix != "mcp." &&
			strings.HasSuffix(prefix, ".") && strings.HasPrefix(toolName, prefix) {
			return true
		}
	}
	return false
}

// decideURLs applies the URL rules to every target that is a URL. An explicit
// prefix wins over the private-network rule — listing an internal URL is a
// conscious decision — and a miss against a non-empty allowlist is not
// allowed. Both are Approve: with a person to ask, an off-list host is a
// question rather than a wall, as it was when fetch asked itself.
func (p DefaultPolicy) decideURLs(c Call) Decision {
	for _, rawURL := range c.Targets {
		if !strings.Contains(rawURL, "://") {
			continue
		}
		if slices.ContainsFunc(p.URLAllowPrefixes, func(prefix string) bool { return strings.HasPrefix(rawURL, prefix) }) {
			continue
		}
		if !p.AllowPrivateNetworks && isPrivateHostURL(rawURL) {
			return Approve(fmt.Sprintf("this run may not reach %q: private and internal addresses are closed to it. Only public URLs can be fetched.", rawURL))
		}
		if len(p.URLAllowPrefixes) > 0 {
			return Approve(fmt.Sprintf("this run may not reach %q. The URLs it may reach start with: %s.",
				rawURL, strings.Join(p.URLAllowPrefixes, ", ")))
		}
	}
	return Allow()
}

// refusalFor is the Reason for a call that needs approval. It is read by the
// model, not by whoever configured the policy: when nobody can be asked the
// script that made the call gets it as the error it throws, and nothing else reaches the model about
// why. So it says what was refused and what the model can do instead,
// and never what an operator could change — the model cannot grant
// itself a tool, and being told how only earns a retry. labs/codeloop
// measured a developer-facing refusal costing a turn and teaching
// nothing, and a model that then claimed to have done what was refused.
func (p DefaultPolicy) refusalFor(toolName, command string) string {
	switch toolName {
	case "writeFile", "editFile":
		return toolName + " is not permitted in this run, so no file was changed. " +
			"Read and search as much as you need, then report the exact change you would make — the file, and the text before and after — instead of making it."
	case "exec":
		if len(p.AllowCommands) > 0 {
			return fmt.Sprintf("this run may not run %q. The commands it may run are: %s. "+
				"Use one of those or the other functions for the rest, and say plainly what you could not do.",
				command, strings.Join(p.AllowCommands, ", "))
		}
		return "exec is not permitted in this run, so no command can be run. " +
			"Do the work with the other functions, and say plainly what you could not verify."
	case "sendEmail":
		return "sendEmail is not permitted in this run, so nothing was sent. Put what you would have sent in your answer instead."
	case "secret":
		return "secret is not permitted in this run. Finish without the value, and say which one you needed."
	}
	return toolName + " is not permitted in this run. Do the task with the functions that are, and say plainly what you could not do."
}

// isPrivateHostURL reports whether rawURL's host is a non-public
// target: an IP literal in one of the nonPublic ranges, or a
// conventional internal hostname. The check is syntactic (IP literals
// and hostname suffixes) — it does not resolve DNS, so a public name
// pointing at a private address (DNS rebinding) is out of scope here
// and belongs to the HTTP client layer. An unparseable URL counts as
// private: conservative default.
func isPrivateHostURL(rawURL string) bool {
	u, err := url.Parse(rawURL)
	if err != nil || u.Hostname() == "" {
		return true
	}
	host := strings.ToLower(u.Hostname())
	if host == "localhost" || strings.HasSuffix(host, ".localhost") ||
		strings.HasSuffix(host, ".local") || strings.HasSuffix(host, ".internal") {
		return true
	}
	ip, err := netip.ParseAddr(host)
	if err != nil {
		return false
	}
	// An IPv4-mapped IPv6 address is judged as the IPv4 address it
	// carries, so ::ffff:127.0.0.1 is loopback like 127.0.0.1.
	ip = ip.WithZone("").Unmap()
	for _, p := range nonPublic {
		if p.Contains(ip) {
			return true
		}
	}
	return false
}

// nonPublic is every range a run is never let reach: the IANA
// special-purpose registries' non-global entries, and the prefixes that
// embed an IPv4 address a gateway would reach on the caller's behalf.
// net.IP's IsPrivate knows only RFC 1918 and ULA, which leaves shared
// address space — what a tailnet hands out — open.
//
// The same list guards apps/weekly's calendar fetch
// (internal/kitchen/calendar_sync.go); agentloop is its own module and
// cannot import it, so a change to one belongs in the other.
var nonPublic = func() []netip.Prefix {
	var ps []netip.Prefix
	for _, s := range []string{
		"0.0.0.0/8",       // this network
		"10.0.0.0/8",      // private
		"100.64.0.0/10",   // shared address space: CGNAT, Tailscale
		"127.0.0.0/8",     // loopback
		"169.254.0.0/16",  // link-local, the cloud metadata service
		"172.16.0.0/12",   // private
		"192.0.0.0/24",    // IETF protocol assignments
		"192.0.2.0/24",    // documentation
		"192.88.99.0/24",  // 6to4 relay anycast
		"192.168.0.0/16",  // private
		"198.18.0.0/15",   // benchmarking
		"198.51.100.0/24", // documentation
		"203.0.113.0/24",  // documentation
		"224.0.0.0/4",     // multicast
		"240.0.0.0/4",     // reserved, and the limited broadcast address

		"::/96",          // unspecified, loopback, the deprecated IPv4-compatible form
		"64:ff9b::/96",   // NAT64, well-known prefix
		"64:ff9b:1::/48", // NAT64, local-use
		"100::/64",       // discard-only
		"2001::/23",      // IETF protocol assignments, Teredo among them
		"2001:db8::/32",  // documentation
		"2002::/16",      // 6to4
		"3fff::/20",      // documentation
		"fc00::/7",       // unique local
		"fe80::/10",      // link-local
		"fec0::/10",      // site-local, deprecated
		"ff00::/8",       // multicast
	} {
		ps = append(ps, netip.MustParsePrefix(s))
	}
	return ps
}()
