# ADR: Overlay Mode for Ubuntu Installer ISOs

**Status**: Proposed
**Date**: 2026-11-27
**Authors**: Image Composer Tool Team
**Technical Area**: Image Composition / Overlay
**Parent ADR**: [Baseline Image Overlay and ISO Composition Boundaries](adr-image-extension.md)

---

## Summary

Overlay mode takes an existing image and adds packages to it. Until now the
baseline had to be a RAW disk image (or one convertible to RAW) and the output was
always RAW. Teams that ship an **installer ISO** could not use overlay mode: an
installer ISO is not an installed system, so there is no disk image to mount and no
way to turn a RAW result back into the vendor's ISO.

This ADR adds an **ISO in, ISO out** path for **Ubuntu** installer ISOs (24.04 and
later layout, validated on 26.04.1 desktop). The baseline is the unmodified Ubuntu
ISO. The output is the same ISO with an extra root-filesystem layer, an extended
package pool, and an `autoinstall.yaml` that makes the installer use them. The
overlay runs offline on the target: everything the installer needs is on the media.

The same change adds two ways to bring in content that is not in an apt repository
(developmental builds), because BKC and platform images need it: pinned downloads
in `packageRepositories`, and pinned downloads in `systemConfig.additionalFiles`.

## Context

- Ubuntu installer ISOs are hybrid images (El Torito for BIOS and UEFI, plus a GPT
  with an appended EFI partition so they boot from a USB stick).
- The installer's root filesystem is a stack of read-only squashfs layers in
  `/casper`, described by `/casper/install-sources.yaml`. The layer stack is read
  from the dotted prefixes of the layer file name: `minimal.standard.en.squashfs` is
  the layers `minimal`, `minimal.standard` and `minimal.standard.en`.
- The ISO carries an apt repository (`/pool`, `/dists`) that the installer uses to
  install the kernel and any requested packages without a network. The installed
  system trusts it through `/etc/apt/sources.list.d/cdrom.sources`, which embeds a
  one-time Canonical key.
- The installer reads an optional `/autoinstall.yaml` at the ISO root. `source.id`,
  `kernel.package` and `packages` are honoured.
- Many vendors ship their own ISO format, and Ubuntu is the large majority of
  our images. The decision is to do Ubuntu first and add other operating systems
  later behind the same builder interface (see [Follow-ups](#follow-ups)).

## Decision

### Selecting the mode

`baseline.source.format: iso` selects the ISO path. It requires
`target.imageType: iso` and `target.os: ubuntu`, and the other direction is also
enforced: an ISO output needs an ISO baseline, because a disk image cannot be
turned into an installer. `baseline.source` accepts `path` or `url`, plus an
optional `sha256` that is always verified.

The providers get their builder through `overlay.NewImageBuilder`, which returns the
existing disk-image `Builder` or the new `ISOBuilder` behind one three-phase
interface (`Preprocess`, `Build`, `Postprocess`). The disk-image path is unchanged.

### Working on an ISO without extracting it

`Preprocess` mounts the ISO read-only, reads `install-sources.yaml`, picks the
installer's default source and mounts each squashfs layer of its stack read-only.
An overlayfs on top of the stack gives the existing overlay stages (baseline
detection, user validation, dependency resolution, preflight, users,
configurations, proxy, additional files) an ordinary writable root. Everything they
write lands in the overlay's upper directory.

### Packages go in the ISO's pool, not into the root

In **pool mode** (the only mode) nothing is installed into the overlay root.
`Build` does two things with packages:

1. Packages the preflight approved for removal (the replaced kernel family) are
   removed from the root. That removal is recorded in the upper directory as
   overlayfs whiteouts, so the installed system does not get the stock kernel.
2. Every package of the resolution plan (the requested packages and their
   dependencies) is copied into `/pool` in a staging tree, and their entries are
   appended to the suite's `Packages` index. `Packages.gz` and the checksums in
   `Release` are refreshed.

The changed `Release` is signed with a **per-build ed25519 key** that lives in a
private GPG home and is deleted when the build ends. This mirrors how Canonical
signs the pool (a one-time key). The signature is ASCII-armored: apt rejects a
binary `Release.gpg` as an unsupported format. The public key goes into the overlay
layer by replacing the `Signed-By` of `cdrom.sources`, so the installed system
trusts the new pool. No signing secret is stored or managed.

### The layer, the catalog and the autoinstall file

`Postprocess` releases the overlay mounts, then builds:

- **The delta layer**: `mksquashfs` of the upper directory, named
  `<stack base>.<layerName>.squashfs` (default `layerName` is `ict`). It is stacked
  on top of the layers the installer already uses, so the language layer stays
  below it.
- **`install-sources.yaml`** that lists **only** a new source `<id>-<layerName>`,
  pointing at the layer, with `kernel.default` set to the replacement kernel (when
  the catalog has one: Ubuntu 24.04's is a plain list of sources and has none; the
  kernel then comes from `autoinstall.yaml`). The ISO's other sources are removed
  from the catalog: they have no overlay layer, so choosing one would install a
  system the build never checked (its stock kernel, none of the template's files,
  and a package set the pool check did not simulate). The source the overlay is
  built on is the ISO's default one, or the one named by `overlayPolicy.iso.source`
  (for example `ubuntu-desktop` for the full desktop instead of the minimized
  default). It must be of type `fsimage-layered`; an unknown id fails the build and
  the error lists the sources the ISO offers. The layer files of the removed
  sources stay on the media.
- **`/autoinstall.yaml`** with `source.id`, `kernel.package` and `packages` as
  exact `name=version` pins of the requested packages. Dependencies are left to apt,
  which finds them in the pool.
- **`md5sum.txt`** updated for every file the overlay adds or changes.

The overlay's `kernelCmdline` and `grubDefault` are written as
`/etc/default/grub.d/99-ict-overlay.cfg` inside the layer, which the installed
system's `grub-mkconfig` reads.

### Checking that the pool installs

The installer installs the `autoinstall.yaml` pins offline, from the pool. A pin
set that apt cannot satisfy (a dependency that is in no repository, two packages
that conflict, a downgrade that leaves a package without its partner) fails only
there, on the target machine, after a long build. So the build checks it first, in
the stage **Verify Package Pool**, which runs between the layer and the ISO write.

The stage mounts the new layer on top of the ISO's layers under a scratch
overlayfs, which is the root the installer sees, and binds the merged ISO and
staged tree at `/cdrom`. Inside that root, with only the layer's `cdrom.sources`
as an apt source, it runs `apt-get -s install` (a simulation; nothing is
installed) for the kernel and the pins. If the combined run fails, each pin is
tried alone, so the error names the pins that cannot be installed and the reasons apt
gives, or says that every pin installs alone but not together. The scratch root
is discarded and the image is not changed. A failure stops the build before the ISO
is written.

### The server installer

The live-server installer reads `/autoinstall.yaml` on the media as a complete,
unattended configuration. A file that only names the source, kernel and packages
made it stop with "neither identity nor user-data provided", where the desktop
installer takes what it finds and asks for the rest. For a source whose `variant` is
`server`, the generated file therefore also sets `interactive-sections: ["*"]`: the
installer asks for language, keyboard, network, storage and the user as it would for
a stock ISO, with the overlay's source preselected, and installs the kernel and
pins named in the file. A fully unattended server install needs a template that
provides the rest of `autoinstall.yaml` itself, which the overlay does not offer.

### Writing the ISO

The new ISO is written by `xorriso -as mkisofs`, from a read-only overlay of the
original ISO's files with the staged files on top. The boot setup is replayed from
what xorriso reports for the original (`-report_el_torito as_mkisofs`): El Torito
entries, the hybrid MBR and GPT, and the appended EFI partition. The result boots
as a CD and as a USB stick. The modification date is not carried over.

### Content that is not in an apt repository

Two template additions, both for **developmental packages and files**; apt
repositories remain the normal path.

- `packageRepositories[].downloads` fetches `.deb` files (or archives of `.deb`
  files) over https into a local repository. The existing local-repository
  machinery (`packages:` entries) already feeds the resolver for overlay builds, so
  these packages get dependency resolution, version selection, preflight, the
  pool, the `autoinstall.yaml` pins and the SBOM like any other package. What was
  missing is the supply-chain controls, which `downloads` adds.
- `systemConfig.additionalFiles[].download` fetches any file, or extracts a
  `.tar`/`.tar.gz`/`.tgz`, into the image (overlay builds only).

Both take the same fields: `url`, a required `sha256`, `tokenEnv` (the name of an
environment variable holding a bearer token), `headers`, and `caCert` (one extra
trusted CA for that download only).

## Alternatives considered

- **Convert the ISO to a RAW image, overlay it, convert back.** Not possible: an
  installer ISO holds installer media, not an installed disk, and the vendor's boot
  setup is lost on the way back.
- **Install the packages into the layer instead of the pool.** Works, but the
  kernel then has to be built and installed in a chroot of the live root, and every
  package is installed in the live layer rather than by the installer. The pool route
  keeps installation with the installer and keeps the layer small (a 4 MB layer in
  the validation build).
- **xorriso modify mode** (`-indev` and `-outdev` on the same ISO). It drops the
  appended EFI partition, so the ISO would not boot from USB.
- **Extract the ISO into a directory tree and repack it.** Needs about 6 GB of extra
  disk and time for every build. The read-only overlay of the original with the
  staged files on top needs neither.
- **Add loose `.deb` files to the plan after resolution.** Would bypass the
  resolver, so their dependencies and the kernel name would have to be guessed. The
  local repository gives the same result through the existing resolver.
- **A new `downloads` mechanism separate from `packages:`.** Rejected in favour of
  extending `packageRepositories`, which the resolver already understands.

## Consequences and limitations

- **Ubuntu only.** The ISO must have the layered `install-sources.yaml` layout, and
  its default source must be of type `fsimage-layered` (the build refuses any other
  type, since the overlay layer would become the whole root filesystem). Validated
  on 26.04.1 desktop and 26.04.1 live-server; 24.04 is not yet tested.
- **Pool mode only.** `disk.maxSize` and
  `overlayPolicy.replaceKernel.enableExtraModules` are rejected for an ISO: there
  is no disk to grow, and the installer builds the initramfs of the installed
  system.
- **Downgrades are installed in the layer.** The installer will not replace a
  package with an older version, so with `overlayPolicy.allowDowngrade` the
  approved downgrades (selected by exact `name_version` pins, as for any overlay)
  are installed in the overlay layer with the existing `dpkg -i` step and its
  dependency audit. The new packages a downgrade needs go in with it. The layer
  grows by the size of those packages, which stay in the pool as well, and the
  installer finds them already installed at the pinned version. **The overlay does
  not hold the downgraded packages** (decided: a hold would also stop their
  security updates, and that should be the image owner's choice). Once the installed
  system has a network repository, `apt upgrade` sees the distribution's newer
  version as an upgrade and replaces the downgraded package. An image that must
  keep the older version needs `apt-mark hold <package>` (or an apt pin) in its own
  first-boot or post-install step.
- **One layer, one language.** The overlay source is a single variation on the
  English layer (or `no-languages`). Other language layers and the enhanced
  secure-boot variations of the original are not offered by the overlay's source.
- **The stock kernel stays on the media.** It is removed from the installed system
  by whiteouts, but its bytes remain in the base layers. Dropping them needs a
  flattened layer and is not done.
- **The live session is unchanged.** The installer's live session still boots the
  stock kernel from `/casper`. Whether it boots on new hardware is a separate
  question that the overlay does not address.
- **`configurations` run in the live layer.** A command that needs a package that
  the overlay adds through the pool cannot see it, because the installer installs
  that package later.
- **The autoinstall file is partial.** It sets the source, kernel and packages;
  the installer still asks for the rest (language, user, disk) and waits on its
  "Ready to install" page.
- **SBOMs.** The delta SBOM lists the overlay's packages. A complete SBOM is
  written only when a base SBOM is available (`baseline.source.sbomPath`, or one in
  the ISO), which the stock Ubuntu ISO does not carry. The delta does not list the
  packages that the replaced kernel removed.
- **Root is required**, as for other overlay builds: mounts, overlayfs, `chroot`.
  `xorriso`, `mksquashfs`, `gpg` and `dpkg-deb` must be installed on the host.

## Security considerations

- The pool is signed with a per-build key that never leaves the build; the public
  half is the only trust the installed system gets from the overlay.
- Downloads are pinned: a download fails, and its file is deleted, when the SHA-256
  differs. `insecureSkipVerify` is not offered; a private CA is added per download
  with `caCert`.
- A token is read from the environment, sent only as an `Authorization: Bearer`
  header, and never appears in templates, logs or error messages (query strings are
  dropped from messages too). The token and the custom headers go only to the host
  the download started at: a redirect to another host drops them, and a redirect to a
  URL that is not https is refused (net/http alone would keep the token across an
  https-to-http redirect on the same host). A missing token variable fails the build
  with a hint to use `sudo -E`.
- Archives are unpacked with every name confined under the destination. Absolute
  paths, `..`, hard links, device nodes, and links that leave the unpacked directory
  are refused; entry count and file size are capped. No entry is written through a
  link the archive created, and every link is resolved on disk after extraction, so a
  chain of links (`a -> .`, `b -> a/..`) cannot lead out of the directory. Files are
  copied into the image with `cp --remove-destination`, so a file already in the
  image that is a link is replaced, not written through.
- Everything the overlay writes into the ISO's root (the apt source that carries the
  new key, the GRUB drop-in) is resolved inside the image the same way, and a link
  there is replaced; the ISO is not trusted, and the build runs as root.
- A build that was killed leaves its mounts behind. Before the work directory is
  deleted, the mounts under it are unmounted, and the build stops without deleting
  anything if one cannot be. The session's mounts are also registered with the
  build's cancel handler, so Ctrl-C unmounts them even while the ISO is being written.
- A downloaded file's destination in the image is resolved with the existing
  root-confined resolver. It follows the image's own symlinks (`/lib` is a link to
  `usr/lib` on Ubuntu) but cannot leave the image root. A symlink at the final
  component (Ubuntu ships some firmware files that way) is replaced by the new file,
  as `install` does, and never written through, because an absolute link target would
  name a path on the host. The link is removed only after the checksum has been
  verified, and an archive is refused when its destination is a link.
- The shell allowlist gains `dpkg-deb`, `mksquashfs` and `unsquashfs`. `gpg`,
  `gpgconf`, `xorriso`, `mount` and `umount` were already allowed.
- The ISO's mount points and the overlayfs options are validated against a strict
  character set before use.

## Validation

Built and tested on the Ubuntu 26.04.1 desktop ISO:

- An overlay with the Intel 7.3 kernel (replacing the stock kernel) and `hello`
  built in about 2m20s. The installer showed the overlay's source, kernel and
  packages on its summary page and installed offline in about 11 minutes. The
  installed disk's `/boot` held only the Intel kernel, GRUB had the template's
  command line and default entry, and the system booted to first-run setup.
- A package that is in no apt repository, supplied through `packageRepositories`,
  reached the pool, the `autoinstall.yaml` pins and the SBOM.
- Token, header, private CA and hash-pinned downloads worked against a local
  https server; a missing token variable failed with a clear message.
- A downloaded file and an unpacked archive landed in the overlay layer.
- The 26.04.1 live-server ISO with the Intel 7.3 kernel and `hello`: the build
  passed every stage, and the installer offered the overlay's source as the default
  ("Ubuntu Server (ict)"). It installed offline from the media; the installed disk had
  only the Intel kernel in `/boot`, `hello` and the kernel headers installed and
  configured, and the template's GRUB command line and default entry. See "The server
  installer" below for the one change the server needed.
- Downgrades (`allowDowngrade`) on the 26.04.1 desktop ISO: the edge GStreamer
  build replaced the ISO's newer Ubuntu one in the layer (dpkg log: `upgrade
  1.28.2-1ubuntu1.1 1.28.2-1ppa1~resolute13`), and the offline install finished with
  every package configured.

Not yet validated: Ubuntu 24.04, Secure Boot with an unsigned kernel, boot
order on real hardware (the validation boots started the installed bootloader from
the UEFI shell), and the live session on new hardware.

## Follow-ups

- Add the NVL-S client template as the first full-size user of the feature.
- Decide whether the guard on local `additionalFiles` destinations should follow
  the image's own symlinks as the download path now does.
- Fetch each download once per build: the resolver prepares local repositories
  twice, so the same files are fetched twice.
- A provider-style adapter per operating system, so that other vendors' ISO formats
  can sit behind the same `ImageBuilder` interface.
- Flattened layers, to drop a replaced kernel's bytes from the media.
