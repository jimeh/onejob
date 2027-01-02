package ssh

import (
	"net/netip"
	"strings"
	"testing"
	"time"

	"github.com/jimeh/onejob/internal/compute"
)

const (
	// outsideNetwork connects a machine to the network namespace "outside", which
	// has an address that may connect and one that may not. It also adds settings
	// of sshd that would lock onejob out or allow passwords.
	outsideNetwork = `ip netns attach machine $$
ip netns add outside
ip link add uplink type veth peer name eth0 netns outside
ip address add 192.0.2.10/24 dev uplink
ip address add 2001:db8::10/64 dev uplink nodad
ip link set uplink up
nsenter --net=/run/netns/outside bash -e <<'END'
for host in 1 2; do
  ip address add 192.0.2.$host/24 dev eth0
  ip address add 2001:db8::$host/64 dev eth0 nodad
done
ip link set eth0 up
END
cat >/etc/ssh/sshd_config.d/0-earlier.conf <<'END'
PubkeyAuthentication no
PermitRootLogin no
PasswordAuthentication yes
KbdInteractiveAuthentication yes
END
cat >/etc/ssh/sshd_config.d/10-later.conf <<'END'
Match User root
  PermitRootLogin yes
  PasswordAuthentication yes
END
`
	// serve makes the program of a server that answers with a text. It goes to the
	// background when it listens.
	serve = `cat >/run/serve.py <<'END'
import os, socket, sys
server = socket.create_server(("::", int(sys.argv[2])), family=socket.AF_INET6, dualstack_ipv6=True)
if os.fork():
    sys.exit()
while True:
    connection, _ = server.accept()
    connection.sendall(sys.argv[1].encode())
    connection.close()
END
`
	// containerNetwork is a setup script that does what Docker does: it creates a
	// bridge with a container, and publishes a port of it. It also flushes the
	// firewall, and starts servers that answer with the place where they run.
	containerNetwork = `set -e
exec 2>/dev/console
ip netns add container
ip link add bridge0 type bridge
ip address add 198.51.100.1/24 dev bridge0
ip address add 2001:db8:1::1/64 dev bridge0 nodad
ip link add port0 type veth peer name eth0 netns container
ip link set port0 master bridge0 up
# The container also connects to its own published port.
ip link set port0 type bridge_slave hairpin on
ip link set bridge0 up
nsenter --net=/run/netns/container bash -e <<'END'
ip address add 198.51.100.2/24 dev eth0
ip address add 2001:db8:1::2/64 dev eth0 nodad
ip link set eth0 up
ip route add default via 198.51.100.1
ip route add default via 2001:db8:1::1
END

cat >/etc/nftables.conf <<'END'
flush ruleset
table inet docker {
  chain publish {
    ip daddr 192.0.2.10 tcp dport 8080 dnat ip to 198.51.100.2:80
    ip6 daddr 2001:db8::10 tcp dport 8080 dnat ip6 to [2001:db8:1::2]:80
  }
  chain prerouting {
    type nat hook prerouting priority dstnat;
    jump publish
  }
  chain output {
    type nat hook output priority dstnat;
    jump publish
  }
  chain postrouting {
    type nat hook postrouting priority srcnat;
    oifname != "lo" masquerade
  }
}
END
nft -f /etc/nftables.conf

` + serve + `python3 /run/serve.py machine 8081
nsenter --net=/run/netns/container python3 /run/serve.py container 80
nsenter --net=/run/netns/outside python3 /run/serve.py outside 80
`
	// connect opens all connections at the same time. Each line of its input has a
	// place, an address there, and an address and port to connect to. It adds what
	// the server sends, or "dropped" if nothing answers.
	connect = `
import concurrent.futures, os, socket, sys

def connect(line):
    place, source, target, port = line.split()[:4]
    with open("/run/netns/" + place) as namespace:
        os.setns(namespace.fileno(), os.CLONE_NEWNET)
    try:
        connection = socket.create_connection((target, port), 3, (source, 0))
    except TimeoutError:
        return "dropped"
    except OSError as error:
        return str(error)
    with connection:
        connection.settimeout(60)
        return connection.recv(9).decode().split("-")[0]

lines = sys.stdin.read().splitlines()
with concurrent.futures.ThreadPoolExecutor(len(lines)) as pool:
    for line, answer in zip(lines, pool.map(connect, lines)):
        print(*line.split()[:4], answer)
`

	fromOutside = `outside 192.0.2.1 192.0.2.10 22 SSH
outside 192.0.2.1 192.0.2.10 8080 dropped
outside 192.0.2.1 192.0.2.10 8081 dropped
outside 192.0.2.2 192.0.2.10 22 dropped
outside 192.0.2.2 192.0.2.10 8080 dropped
outside 192.0.2.2 192.0.2.10 8081 dropped
outside 2001:db8::1 2001:db8::10 22 SSH
outside 2001:db8::1 2001:db8::10 8080 dropped
outside 2001:db8::1 2001:db8::10 8081 dropped
outside 2001:db8::2 2001:db8::10 22 dropped
outside 2001:db8::2 2001:db8::10 8080 dropped
outside 2001:db8::2 2001:db8::10 8081 dropped
`
	fromInside = `machine 192.0.2.10 192.0.2.10 8080 container
machine 192.0.2.10 192.0.2.1 80 outside
container 198.51.100.2 192.0.2.10 8080 container
container 198.51.100.2 192.0.2.1 80 outside
machine 2001:db8::10 2001:db8::10 8080 container
machine 2001:db8::10 2001:db8::1 80 outside
container 2001:db8:1::2 2001:db8::10 8080 container
container 2001:db8:1::2 2001:db8::1 80 outside
`
	// fromOutsideOpen is fromOutside without a firewall. It proves that nothing
	// else dropped the connections.
	fromOutsideOpen = `outside 192.0.2.1 192.0.2.10 22 SSH
outside 192.0.2.1 192.0.2.10 8080 container
outside 192.0.2.1 192.0.2.10 8081 machine
outside 192.0.2.2 192.0.2.10 22 SSH
outside 192.0.2.2 192.0.2.10 8080 container
outside 192.0.2.2 192.0.2.10 8081 machine
outside 2001:db8::1 2001:db8::10 22 SSH
outside 2001:db8::1 2001:db8::10 8080 container
outside 2001:db8::1 2001:db8::10 8081 machine
outside 2001:db8::2 2001:db8::10 22 SSH
outside 2001:db8::2 2001:db8::10 8080 container
outside 2001:db8::2 2001:db8::10 8081 machine
`
)

// wantConnections makes the connections in want, and compares the answers.
func (m *machine) wantConnections(when, want string) {
	m.t.Helper()
	got := m.mustExec("python3 -c '" + connect + "' <<'END'\n" + want + "END\n")
	if got != want {
		m.t.Errorf("connections %s:\n%s\nwant:\n%s", when, got, want)
	}
}

var (
	lockedDownSources = []netip.Prefix{
		netip.MustParsePrefix("192.0.2.1/32"),
		netip.MustParsePrefix("2001:db8::1/128"),
		// The test itself connects through Docker, from one of these.
		netip.MustParsePrefix("10.0.0.0/8"),
		netip.MustParsePrefix("172.16.0.0/12"),
		netip.MustParsePrefix("192.168.0.0/16"),
		netip.MustParsePrefix("192.168.0.0/24"), // Prefixes may overlap.
	}
	// forwarding has the flags of a container that forwards packets.
	forwarding = []string{
		"--sysctl", "net.ipv4.ip_forward=1",
		"--sysctl", "net.ipv6.conf.all.forwarding=1",
		"--sysctl", "net.ipv6.conf.all.disable_ipv6=0",
		"--sysctl", "net.ipv6.conf.default.disable_ipv6=0",
	}
)

func TestLockedDown(t *testing.T) {
	m := bootWith(t, lockedDownSources, containerNetwork, outsideNetwork, forwarding...)
	p := m.provider()
	m.waitIdle(p)

	got := m.mustExec(`sshd -T -C user=root,host=onejob,addr=192.0.2.1 |
  grep -E '^(pubkey|password|kbdinteractive)authentication |^permitrootlogin ' | sort`)
	if want := `kbdinteractiveauthentication no
passwordauthentication no
permitrootlogin without-password
pubkeyauthentication yes
`; got != want {
		t.Errorf("sshd settings:\n%s\nwant:\n%s", got, want)
	}

	m.wantConnections("after the setup", fromOutside+fromInside)
	m.mustExec("systemctl start nftables && systemctl reload nftables")
	m.wantConnections("after a reload of nftables", fromOutside+fromInside)
	m.mustExec("systemctl stop nftables")
	m.wantConnections("after a stop of nftables", fromOutside) // It removed the published port.
	m.mustExec("systemctl start nftables && systemctl restart nftables ssh")
	m.wantConnections("after a restart of nftables and ssh", fromOutside+fromInside)
	m.wantCheck(p, compute.Status{Ready: true}, nil)

	m.mustExec("nft delete table inet onejob")
	m.wantConnections("without the firewall", fromOutsideOpen)
}

// A disk template can already have Docker. It must not start before the firewall, and its
// own rules must not open a port.
func TestLockedDownWithDocker(t *testing.T) {
	t.Parallel()
	need(t, buildDockerImage)
	const (
		// Docker may change the settings of the network in the namespace of the machine,
		// but all others in /proc/sys belong to the host.
		prepare = outsideNetwork + `mount --bind /proc/sys/net /proc/sys/net
mount -o remount,bind,rw /proc/sys/net
mkdir -p /etc/docker
echo '{"bip": "198.51.100.1/24"}' >/etc/docker/daemon.json
`
		// The image only has the links to /usr, which comes from the machine.
		setup = `set -e
exec 2>/dev/console
` + serve + `
tar -c -C / bin $(cd / && compgen -G 'lib*') | docker import - links
docker run -d --name web -p 8080:80 -v /usr:/usr:ro -v /run/serve.py:/serve.py:ro links sleep infinity
docker exec web bash -c 'python3 /serve.py container 80 >/dev/null 2>&1'
ip netns attach container "$(docker inspect --format '{{.State.Pid}}' web)"
nsenter --net=/run/netns/outside python3 /run/serve.py outside 80
`
		blocked = `outside 192.0.2.1 192.0.2.10 22 SSH
outside 192.0.2.1 192.0.2.10 8080 dropped
outside 192.0.2.2 192.0.2.10 8080 dropped
outside 2001:db8::1 2001:db8::10 8080 dropped
outside 2001:db8::2 2001:db8::10 8080 dropped
`
		inside = `machine 192.0.2.10 192.0.2.10 8080 container
container 198.51.100.2 192.0.2.1 80 outside
`
		open = `outside 192.0.2.1 192.0.2.10 8080 container
outside 192.0.2.2 192.0.2.10 8080 container
outside 2001:db8::1 2001:db8::10 8080 container
outside 2001:db8::2 2001:db8::10 8080 container
`
	)
	m := bootImage(t, dockerImage, lockedDownSources, setup, prepare, append([]string{
		// Docker cannot use the file system of a container for its images.
		"--volume", "/var/lib/docker", "--volume", "/var/lib/containerd",
	}, forwarding...)...)
	p := m.provider()
	m.waitIdle(p)

	m.mustExec("ip link show docker0")
	if got := m.mustExec("nft list set inet onejob outside"); !strings.Contains(got, `"uplink"`) ||
		strings.Contains(got, "docker0") {
		t.Errorf("want uplink and not docker0 in the set:\n%s", got)
	}
	m.wantConnections("after the setup", blocked+inside)
	m.mustExec("nft delete table inet onejob")
	m.wantConnections("without the firewall", open+inside)
}

// The other tests only use the default port on the machine.
func TestFirewallPort(t *testing.T) {
	p, err := New(Config{Key: newKey(t), AllowedSources: everyone, Port: 2222})
	if err != nil {
		t.Fatal(err)
	}
	userData, err := p.UserData("onejob-test", "")
	if err != nil {
		t.Fatal(err)
	}
	if want := `"onejob","onejob-test","2222","0.0.0.0/0"]`; !strings.Contains(userData, want) {
		t.Errorf("the boot program does not get the arguments %s", want)
	}
}

func TestFirewallNotLoaded(t *testing.T) {
	m := bootWith(t, everyone, "echo setup-began >/dev/console", `cat >/usr/sbin/nft <<'END'
#!/bin/sh
echo nft-failed >/dev/console
exit 1
END
`)
	m.waitStopped()
	if !strings.Contains(m.console.String(), "nft-failed") {
		t.Error("the machine stopped for another reason")
	}
	if strings.Contains(m.console.String(), "setup-began") {
		t.Error("the setup script ran without a firewall")
	}
}

func TestFirewallNotRestored(t *testing.T) {
	m := boot(t, "rm /run/onejob.nft; echo setup-began >/dev/console")
	m.waitConsole("setup-began")
	p := m.provider()
	deadline := time.After(patience)
	for {
		// The machine can stop during a Check, so only its answer counts.
		if status, _ := p.Check(t.Context(), m.Machine); status.Ready {
			t.Fatal("the machine is ready without its firewall")
		}
		select {
		case <-m.stopped:
			return
		case <-deadline:
			t.Fatal("the machine did not stop")
		case <-time.After(500 * time.Millisecond):
		}
	}
}
