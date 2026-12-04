# Restore scripts and the rescue image

> [!NOTE]
> **Prototype.** Part of the AI-HA prototype. The scripts and the rescue image
> layout may change between releases. The image below was built and tested
> with SystemRescue 13.02 on x86_64.

A restore boots a new instance into a rescue environment,
[SystemRescue](https://www.system-rescue.org/), where `aiha-rescue` claims the
restore job and writes the backup set onto the instance's disk. The scripts here
get the instance there.

| File | Runs on | What it does |
| --- | --- | --- |
| `aiha-init.sh` | the new instance, as its user data | Downloads `setup-sysres.sh` and `aiha-rescue`, runs `setup-sysres.sh`, installs `aiha-rescue` and the restore's `recovery.env` under `/autorun/aiha/`, and reboots |
| `setup-sysres.sh` | the new instance, called by `aiha-init.sh` | Downloads the rescue image `sysres.tar`, checks its SHA-256, extracts it into `/`, adds a GRUB entry `sysres` and selects it for the next boot |
| `autorun2` | the rescue environment | Part of the rescue image. Runs `aiha-rescue rescue` |

`aiha-framework restore create` prints the values `aiha-init.sh` needs for one
restore. The rescue image is the same for every restore. You build it once, as
described below, and keep it in your own object storage.

## What the rescue image holds

`sysres.tar` is SystemRescue's own files plus a few AI-HA additions. Its
top-level entries are these, with no wrapper directory:

```
sysresccd/                 from the SystemRescue ISO, unchanged
sysrescue.d/
  100-defaults.yaml        from the ISO, unchanged
  200-aiha.yaml            AI-HA settings: copytoram, optional root password
autorun/
  autorun0                 applies iptables.rules
  iptables.rules           firewall rules for the rescue environment
  autorun1                 waits for the network
  autorun2                 runs aiha-rescue (rescue/autorun2)
```

`setup-sysres.sh` extracts it to the root of the instance's root filesystem.
That is the layout of SystemRescue's [Installing SystemRescue on the
disk](https://www.system-rescue.org/manual/Installing_SystemRescue_on_the_disk/):
the whole `sysresccd/` directory at the root of the partition. Its GRUB entry
boots `sysresccd/boot/x86_64/vmlinuz` with `archisobasedir=sysresccd`, naming
the root filesystem by UUID (`archisodevice=/dev/disk/by-uuid/…`) rather than
by label.

SystemRescue then reads `sysrescue.d/` and `autorun/` from the root of that
filesystem. Each addition has a purpose:

- **`copytoram`** is required. The disk SystemRescue boots from is the disk the
  restore formats. `copytoram` loads the whole system into memory, the autorun
  directory included, so nothing runs from that disk. SystemRescue puts the
  memory it needs at 2 GB or more, so the instance must have at least that.
- **`autorun0` and `iptables.rules`** set the firewall. SystemRescue's own
  firewall already blocks incoming connections. These rules replace its IPv4
  rules so that SSH and ping are let in for troubleshooting and nothing else
  is. Outgoing traffic, to the framework and the backup repository, is allowed.
  IPv6 keeps SystemRescue's default rules.
- **`autorun1`** waits up to 90 seconds for the network, which `aiha-rescue`
  needs to reach the framework.
- **`autorun2`** claims the restore job and runs it.
- **`rootcryptpass`** (optional) sets a root password so that an operator can
  log in over SSH during a restore. Leave it out if nobody will. If you set
  it, let SSH in only from where operators connect, in the instance's security
  group or network firewall.

Autorun runs `autorun0`, `autorun1` and `autorun2` in that order. With the
default `ar_ignorefail: false`, a script that fails stops the chain, so no
restore starts without the firewall rules and the network.

What differs per restore is not in the image. `aiha-init.sh` puts `aiha-rescue`
and `recovery.env` under `/autorun/aiha/` after the image is extracted.

## Building the image

You need an x86_64 Linux machine with root access, about 3 GB of free space,
`gpg`, `mkpasswd` (in the `whois` package) if you set a root password, and a
checkout of this repository for `rescue/autorun2`.

A SystemRescue boot also works, which is how the tested image was made. Boot the
ISO in a VM with an empty disk attached, mount the disk, and work there. The
ISO's contents are under `/run/archiso/bootmnt` in place of the loop mount in
step 2.

### 1. Download and verify SystemRescue

From the [Download](https://www.system-rescue.org/Download/) page, get the amd64
ISO with its `.sha512` and `.asc` files, and the signing key the page links.
Pin the version you test with:

```sh
SYSRES_VERSION=13.02
ISO=systemrescue-$SYSRES_VERSION-amd64.iso

sha512sum --check "$ISO.sha512"
gpg --import <signing key from the Download page>
gpg --verify "$ISO.asc" "$ISO"
```

### 2. Copy SystemRescue's files

Copy the whole `sysresccd/` directory and the default configuration out of the
ISO, unchanged:

```sh
mkdir -p /mnt/sysres-iso sysres
mount -o loop,ro "$ISO" /mnt/sysres-iso
cp -a /mnt/sysres-iso/sysresccd /mnt/sysres-iso/sysrescue.d sysres/
umount /mnt/sysres-iso
chmod -R u+w sysres          # files from an ISO are read-only
```

### 3. Add the AI-HA settings

Write `sysres/sysrescue.d/200-aiha.yaml`.
[Configuring SystemRescue](https://www.system-rescue.org/manual/Configuring_SystemRescue/)
reads the files in `sysrescue.d/` in name order, and a later file overrides an
earlier one. A name starting with `200-` therefore applies on top of the ISO's
`100-defaults.yaml`.

```yaml
---
global:
    copytoram: true
    # Optional: the root password, for SSH and the console, as a hash.
    rootcryptpass: "<output of mkpasswd>"

sysconfig:
    # Optional: any IANA time zone name. The default is UTC.
    timezone: "Asia/Seoul"
```

To make the hash, run `mkpasswd` and give it the password when it asks, so the
password stays out of your shell history. Quote its whole output, `$6$`
included. The file then holds the hash, so make it readable by root only:

```sh
mkpasswd --method=sha-512
chmod 0600 sysres/sysrescue.d/200-aiha.yaml
```

### 4. Add the autorun scripts

[Autorun](https://www.system-rescue.org/manual/Run_your_own_scripts_with_autorun/)
runs `autorun0` to `autorun9` and `autorunA` to `autorunF` from the `autorun`
directory at the root of the boot device.

`sysres/autorun/autorun0`:

```bash
#!/bin/bash
set -euo pipefail

AUTORUN_DIR=/run/archiso/bootmnt/autorun

echo "[firewall] applying IPv4 rules"
iptables-restore --wait 10 < "$AUTORUN_DIR/iptables.rules"

echo "[firewall] rules applied"
iptables -S
```

`sysres/autorun/iptables.rules`:

```
*filter
:INPUT DROP [0:0]
:FORWARD DROP [0:0]
:OUTPUT ACCEPT [0:0]
-N LOGDROP
-A INPUT -m conntrack --ctstate RELATED,ESTABLISHED -j ACCEPT
-A INPUT -i lo -j ACCEPT
-A INPUT -p tcp --dport 22 -m conntrack --ctstate NEW -j ACCEPT
-A INPUT -p icmp -m icmp --icmp-type 8 -m conntrack --ctstate NEW -j ACCEPT
-A INPUT -j LOGDROP
-A LOGDROP -m limit --limit 10/sec -j LOG --log-prefix "iptables-dropped: "
-A LOGDROP -j DROP
COMMIT
```

`sysres/autorun/autorun1`:

```bash
#!/bin/bash
set -euo pipefail

TIMEOUT_SEC=90

echo "[agent] waiting for the network"

if ! nm-online -q -t $TIMEOUT_SEC; then
    echo "[agent] network not up after ${TIMEOUT_SEC}s" >&2
    exit 1
fi
```

`autorun2` is [autorun2](autorun2) in this directory. Install it, then set the
modes:

```sh
install -m 0755 <repository>/rescue/autorun2 sysres/autorun/autorun2
chmod 0755 sysres/autorun/autorun0 sysres/autorun/autorun1
chmod 0644 sysres/autorun/iptables.rules
```

### 5. Make the tar and its checksum

```sh
tar --create --file=sysres.tar --directory=sysres sysresccd sysrescue.d autorun
sha256sum sysres.tar | tee sysres.tar.sha256
```

Check that the files `setup-sysres.sh` and `aiha-init.sh` look for are there.
The command prints these four paths:

```sh
tar -tf sysres.tar | grep -xE 'sysresccd/boot/x86_64/(vmlinuz|sysresccd\.img)|sysresccd/x86_64/airootfs\.sfs|autorun/autorun2'
```

## Publishing the image

Upload `sysres.tar` to your object storage, next to `setup-sysres.sh` and
`aiha-rescue`, and keep it private. For example, with the AWS CLI:

```sh
aws s3 cp sysres.tar s3://<bucket>/rescue/sysres.tar
aws s3 presign s3://<bucket>/rescue/sysres.tar --expires-in 86400
```

Put the presigned URL in `SYSRES_URL` and the SHA-256 in `SYSRES_SHA256` in
`aiha-init.sh`. The URL must still be valid when the instance boots. It may be
plain HTTP: `setup-sysres.sh` reads nothing from the archive before its SHA-256
matches.

Keep the image in your own storage rather than publishing it. It carries the
root password hash if you set one. A public copy would also make you a
distributor of SystemRescue, with the obligations of its licences.

## Updating SystemRescue

Build a new image from the new ISO, following the same steps. Copy the new
`sysresccd/` and `100-defaults.yaml` as they are, and carry over
`200-aiha.yaml` and the autorun files. Test a restore with it before you
replace `SYSRES_URL` and `SYSRES_SHA256`.
