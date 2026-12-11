# yamn test network

A private yamn network for testing: one remailer on each of the machines
in [`nodes.txt`](nodes.txt), with mail between them and nowhere else. It
isn't announced to the public pingers, and no mail can leave it.

## How it fits together

- **Names and addresses.** A node is named after the last two octets of
  its IP (10.10.11.101 is `11101`). Its domain is `<name>.yamn.test`, and
  its remailer is `mix@<name>.yamn.test`. `.test` is reserved and never
  resolves on the internet; `nodes.txt` maps node names to IPs, so the
  test domains need no DNS.
- **Mail.** [`tnode mx`](tnode) is a small SMTP relay (Go standard library
  only) on port 2525 of every node:
  - mail for its own domain goes into the Maildir of the local part, with
    anything after a `+` ignored (`pinger+token@` is `pinger@`); it adds
    `X-Original-To` with the address as received;
  - mail for another node's domain is forwarded to that node's relay,
    with retries for up to 48 hours;
  - **any other recipient is refused**, so nothing leaks out, and there
    are no bounces.

  yamn sends through it: `smtp_relay: 127.0.0.1`, port 2525.
- **Remailers.** One yamn daemon per node, as the user `yamn-test` (yamn
  refuses root), exit or middleman as `nodes.txt` says. The pool sends
  every 2 minutes whatever it has (`size: 0`, `min_send: 1`): a test
  network has too little traffic for the defaults.
- **Keyring and stats.** In step 1, the hub serves `pubring.mix` (the
  remailers' `key.txt` files) and an `mlist2.txt` that lists every
  remailer as perfect, both over http on port 8080 ([`tnode www`](tnode)).
  Every node serves its `key.txt` at `/key.txt`, and the hub collects them
  every 30 minutes, so its keyring follows the remailers' key rotations; a
  node that doesn't answer keeps its last entry. `testnet.sh keyring` does
  the same at once. In step 2, go-echolot pingers on the
  nodes with the `pinger` role measure the network and publish signed
  files; tnode delivers `pinger@` to `/var/lib/go-echolot/Maildir` and
  serves `/var/lib/go-echolot/results` at `/pinger/`.
- **Who may connect.** Both `tnode mx` and `tnode www` accept connections
  only from the nodes `nodes.txt` lists by IP address, from loopback, and
  from what `-allow` adds, so a node on a public address serves only the
  other nodes. No DNS is involved: a node listed by host name is not
  allowed by its name (tnode logs which ones at start); put its addresses
  in `~yamn-test/testnet/allow.txt` on every node (addresses or prefixes,
  separated by blanks or lines, `#` comments), which `node.sh` passes as
  `-allow`. The same goes for a node that connects from an address
  `nodes.txt` doesn't list (a second address, IPv6). `testnet.sh deploy`
  doesn't copy allow.txt and `clean` removes it. An IPv6 prefix doesn't
  cover IPv4 clients (`::/0` isn't everyone). Link-local addresses and
  prefixes (`fe80::/10`, `169.254.0.0/16`) and zoned addresses
  (`fe80::1%eth0`) aren't supported: tnode refuses them at start. Others get `554` from mx and
  a closed connection from www, logged at most once per 10 minutes per
  address.
- **The hub** also has the inbox (`inbox@<hub>.yamn.test`) and a yamn
  client that sends test messages through random chains.

A variant with one container per public server is in [`docker/`](docker).

## Use

`testnet.sh` runs on a workstation that reaches the nodes as root over ssh.
`build` compiles nothing on the workstation or the nodes: it takes a test
host from the job queue (`jobq.sh`, override the agent name with
`JOBQ_AGENT=`), builds the committed HEAD there and copies the two static
binaries back to `build/`. It asks for one of the KVM VMs in `BUILD_HOSTS`
first (reached through the jump host `JUMP`, default mbox-mo1) and falls
back to any free nuc container when the VM it got does not answer. A host
without Go gets the official go.dev tarball of `GO_VERSION` (default
1.27.4; checked against go.dev's sha256) in `/usr/local/go`; a newer `go`
line in `go.mod` makes that Go fetch the newer toolchain itself.

```sh
./testnet.sh build     # static yamn (committed HEAD) and tnode
./testnet.sh deploy    # copy them, write each node's configs
./testnet.sh init      # each remailer creates its keys
./testnet.sh start     # the hub first, then the others
./testnet.sh keyring   # publish the keys on the hub now (it also does so every 30 minutes)
./testnet.sh send 5    # 5 test messages from the hub to its inbox
./testnet.sh inbox     # what arrived (a 3-hop chain takes ~5-10 minutes)
./testnet.sh status    # daemons, pool, Maildir and spool per node
./testnet.sh log 11103 mx       # also www, yamn (daemon output) or remailer (yamn.log)
./testnet.sh stop
./testnet.sh boot      # start at boot (deploy does this; noboot undoes it)
./testnet.sh clean     # stop, noboot and remove ~yamn-test/testnet
```

After a reboot the nodes start by themselves: `boot` installs a systemd
unit, `yamn-testnet.service` (`User=yamn-test`, runs `node.sh start` and,
at shutdown, `node.sh stop`), or on OpenRC (Alpine, Gentoo) the scripts
`/etc/local.d/yamn-testnet.start` and `.stop`, with the `local` service
added to the default runlevel. The order doesn't matter: a remailer that
can't reach the hub yet keeps its keyring and tries again on its next
loop, and the relays retry their mail.

Commands that take nodes run on all of them without arguments, six at a
time (`PAR=`). On a node, everything is in `~yamn-test/testnet`: `bin/`,
`remailer/` (the yamn directory), `mx/spool`, `log/`, `run/` (pid files)
and, on the hub, `www/`, `inbox/` and `client/`. [`node.sh`](node.sh)
does the work there and can be run by hand as `yamn-test`.

## Forged-key test (go-echolot phase 4 milestone)

Run on 2026-10-25 with the three go-echolot pingers (11102, 11107, 11114).
go-echolot's session wrote a copy of 11114's `pubring.mix` in which
`mix@11103.yamn.test` has another key (`907bb07d` → `691a0cb7`, a new
public key with a matching keyid), signed with 11114's real key and the
daemon's trusted comment, at `/var/lib/go-echolot/results/forged/`
(served at `http://10.10.11.114:8080/pinger/forged/`; the pingers
themselves never read it). On the hub, `fclient` is a copy of `pclient`
with pinger 11114 pointed there:

| Case | Pingers reachable | Result |
|---|---|---|
| 1 | 11102, 11107 (honest), 11114 (forged) | 11103 keeps `907bb07d` (11102 + 11107); log: `pingers disagree: 11103 691a0cb7 (11114); 11103 907bb07d (11102, 11107)` |
| 2 | 11107 (honest), 11114 (forged) | neither key reaches quorum 2: 11103 is left out; the 15 keys both agree on are used |
| 3 | 11114 (forged) only | `only 1 of 3 pinger(s) have a usable keyring, key_quorum is 2; keeping the current one`; keyring unchanged |

The forged key was in no merged keyring. For case 2 and 3, the down
pingers' stored copies were removed first: a pinger that is down keeps
counting with its last accepted copy until its signature expires (48 hours
for go-echolot's keyrings).
