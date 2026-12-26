package linkhost

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"regexp"
	"slices"
	"strconv"
	"strings"

	link "project-alpha/internal/interconnect"
)

var interfaceName = regexp.MustCompile("^[[:alnum:]_.-]{1,15}$")

type firewallPolicy struct {
	forward []string
	output  []string
}

func (p *firewallPolicy) rules(parent string) []string {
	if p != nil {
		switch parent {
		case "FORWARD", "DOCKER-USER":
			return p.forward
		case "OUTPUT":
			return p.output
		}
	}
	return nil
}

type policyEndpoint struct {
	ip, dev, mac string
	local        bool
}

func policy(c link.Config, nic string, macs map[link.Ref]string) *firewallPolicy {
	endpoints := map[link.Ref]policyEndpoint{}
	for _, e := range c.Endpoints {
		peer := policyEndpoint{ip: e.IP.String(), dev: nic, mac: macs[e.Ref], local: e.Node == c.Node}
		if peer.local {
			peer.dev = e.Bridge()
		}
		endpoints[e.Ref] = peer
	}
	allow := &firewallPolicy{}
	for _, l := range c.Connections {
		if !l.Enabled {
			continue
		}
		a, b := endpoints[l.A], endpoints[l.B]
		for _, r := range l.Rules {
			if !r.Enabled {
				continue
			}
			if r.Direction != "ba" {
				allow.grant(a, b, r)
			}
			if r.Direction != "ab" {
				allow.grant(b, a, r)
			}
		}
	}
	if len(allow.forward) == 0 {
		return nil
	}
	return allow
}

// Replies and fragmentation-needed errors must belong to a direction that is
// still authorized. An old conntrack entry alone must never preserve a grant.
func (p *firewallPolicy) grant(a, b policyEndpoint, r link.Rule) {
	protocol, orig, reply, ctProtocol, ctPort := "", "", "", "", ""
	if r.Protocol != "all" {
		protocol = " -p " + r.Protocol
		ctProtocol = " --ctproto " + r.Protocol
	}
	if r.First != 0 {
		port := strconv.Itoa(int(r.First))
		if r.Last != r.First {
			port += ":" + strconv.Itoa(int(r.Last))
		}
		orig = " --dport " + port
		reply = " --sport " + port
		ctPort = " --ctorigdstport " + port
	}
	flow := func(s, t policyEndpoint, ports, state, dir string) string {
		return fmt.Sprintf("-i %s -o %s -s %s -d %s%s%s -m mac --mac-source %s -m conntrack --ctdir %s --ctstate %s", s.dev, t.dev, s.ip, t.ip, protocol, ports, s.mac, dir, state)
	}
	p.forward = append(p.forward, flow(a, b, orig, "NEW,ESTABLISHED", "ORIGINAL"), flow(b, a, reply, "ESTABLISHED", "REPLY"))
	fragmentation := func(source, target policyEndpoint, dir string) {
		// ICMP errors run opposite to the quoted packet. The outer source can be
		// a router, so bind ingress MAC and the connection's original tuple.
		related := fmt.Sprintf("-d %s -p icmp --icmp-type fragmentation-needed -m conntrack --ctstate RELATED --ctdir %s --ctorigsrc %s --ctorigdst %s%s%s", target.ip, dir, a.ip, b.ip, ctProtocol, ctPort)
		p.forward = append(p.forward, fmt.Sprintf("-i %s -o %s -m mac --mac-source %s %s", source.dev, target.dev, source.mac, related))
		if target.local {
			// Locally generated errors have no ingress interface or MAC.
			p.output = append(p.output, "-o "+target.dev+" "+related)
		}
	}
	fragmentation(b, a, "REPLY")
	fragmentation(a, b, "ORIGINAL")
}

type firewallController struct{ exec *hostExec }

type chain struct{ binary, table, parent, name string }

var chains = []chain{
	{"iptables", "mangle", "FORWARD", "ALPHA-LINK-GUARD"},
	{"iptables", "mangle", "INPUT", "ALPHA-LINK-HOST"},
	{"iptables", "mangle", "OUTPUT", "ALPHA-LINK-OUT"},
	{"ip6tables", "mangle", "FORWARD", "ALPHA-LINK-GUARD"},
	{"ip6tables", "mangle", "INPUT", "ALPHA-LINK-HOST"},
	{"ip6tables", "mangle", "OUTPUT", "ALPHA-LINK-OUT"},
	{"iptables", "filter", "DOCKER-USER", "ALPHA-LINK-ACCESS"},
}

func (h *firewallController) chain(ctx context.Context, ch chain, lines []string, remove bool) error {
	args := []string{"-w", "5", "-t", ch.table, "-S"}
	listing, err := h.exec.run(ctx, nil, "", ch.binary, args...)
	if err != nil {
		return err
	}
	rules := strings.Split(strings.ReplaceAll(strings.TrimSpace(listing), "\"", ""), "\n")
	marker := "-m comment --comment alpha-link-" + h.exec.install.Worker
	owned := "-A " + ch.name + " " + marker + " -j RETURN"
	jump := "-A " + ch.parent + " " + marker + " -j " + ch.name
	exists := slices.Contains(rules, "-N "+ch.name)
	if exists && !slices.Contains(rules, owned) {
		return fmt.Errorf("防火墙链 %s 已被占用", ch.name)
	}
	var edits []string
	if exists {
		edits = append(edits, "-F "+ch.name)
	}
	for _, line := range rules {
		if line == jump {
			edits = append(edits, "-D "+strings.TrimPrefix(jump, "-A "))
		}
	}
	if remove {
		if exists {
			edits = append(edits, "-X "+ch.name)
		}
	} else {
		if !exists {
			edits = append(edits, ":"+ch.name+" - [0:0]")
		}
		for _, line := range lines {
			edits = append(edits, "-A "+ch.name+" "+line)
		}
		edits = append(edits, owned, "-I "+ch.parent+" 1 "+marker+" -j "+ch.name)
	}
	if len(edits) == 0 {
		return nil
	}
	_, err = h.exec.run(ctx, nil, "*"+ch.table+"\n"+strings.Join(edits, "\n")+"\nCOMMIT\n", ch.binary+"-restore", "--wait", "5", "--noflush")
	return err
}

func (h *firewallController) apply(ctx context.Context, endpoints []link.Endpoint, allow *firewallPolicy, access bool) error {
	bridges := make([]string, 0, len(endpoints))
	for _, e := range endpoints {
		bridges = append(bridges, e.Bridge())
	}
	slices.Sort(bridges)
	order := slices.Clone(chains)
	// Close the IPv4 forwarding gate first, reopen it last after every guard is installed.
	if allow != nil && !access {
		order = append(order[1:], chains[0])
	}
	for _, ch := range order {
		if (ch.name == "ALPHA-LINK-ACCESS") != access {
			continue
		}
		var lines []string
		if ch.binary == "iptables" {
			for _, rule := range allow.rules(ch.parent) {
				target := "RETURN"
				if access {
					target = "ACCEPT"
				}
				lines = append(lines, rule+" -j "+target)
			}
		}
		if ch.binary == "iptables" && (ch.parent == "FORWARD" || access) {
			for _, e := range endpoints {
				lines = append(lines, "-s "+e.IP.String()+" -j DROP", "-d "+e.IP.String()+" -j DROP")
			}
		}
		for _, br := range bridges {
			if ch.parent != "OUTPUT" {
				lines = append(lines, "-i "+br+" -j DROP")
			}
			if ch.parent != "INPUT" {
				lines = append(lines, "-o "+br+" -j DROP")
			}
		}
		if err := h.chain(ctx, ch, lines, false); err != nil {
			return err
		}
	}
	return nil
}

// Snapshot only our chains and the precedence of our own jumps. Other Docker or
// site firewall changes must not invalidate a successfully applied policy.
func (h *firewallController) digest(ctx context.Context) (string, error) {
	hash := sha256.New()
	tables := map[string][]string{}
	for _, ch := range chains {
		key := ch.binary + "/" + ch.table
		rows, ok := tables[key]
		if !ok {
			listing, err := h.exec.run(ctx, nil, "", ch.binary, "-w", "5", "-t", ch.table, "-S")
			if err != nil {
				return "", err
			}
			rows = strings.Split(strings.ReplaceAll(listing, "\"", ""), "\n")
			tables[key] = rows
		}
		jump := "-A " + ch.parent + " -m comment --comment alpha-link-" + h.exec.install.Worker + " -j " + ch.name
		first := slices.IndexFunc(rows, func(row string) bool { return strings.HasPrefix(row, "-A "+ch.parent+" ") })
		if first < 0 || rows[first] != jump {
			return "", fmt.Errorf("互联防火墙跳转 %s 已改变", ch.parent)
		}
		fmt.Fprintln(hash, key)
		for _, row := range rows {
			if strings.HasPrefix(row, "-A "+ch.name+" ") {
				fmt.Fprintln(hash, row)
			}
		}
	}
	return hex.EncodeToString(hash.Sum(nil)), nil
}
