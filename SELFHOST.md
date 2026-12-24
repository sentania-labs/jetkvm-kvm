# Self-hosted build of the JetKVM app

This fork builds the JetKVM device app from upstream `dev` plus the upstream
pull requests named in `overlay-prs.txt`, until upstream ships them. Its only
code of its own is the patch files in `overlay-patches/` (see below). The
additions are `overlay-prs.txt`, `overlay-patches/`, `SELFHOST.md` and
`.github/workflows/overlay.yml`, so syncing `selfhost` with upstream never
conflicts.

## What is built

The workflow (daily and on manual dispatch) fetches upstream `dev`, merges
each listed PR head in order, and builds what `./dev_deploy.sh -i` installs
(`make build_release`). A prerelease `release/<version>` is published with:

- `jetkvm_app` and `jetkvm_app.sha256`
- `jetkvm-cloud-ui-<version>.tar.gz` and its `.sha256`: the cloud UI for that
  version, built from the same merged tree (`scripts/build_cloud_ui.sh`)

A merge conflict, a PR that vanished or already merged upstream, or a failed
build fails the run and publishes nothing. If upstream `dev` and every PR head
are unchanged since the last release, nothing is published. On pull requests
the workflow builds without publishing.

## Own patches

`overlay-patches/*.patch` are `git format-patch` files, applied with `git am`
in file name order after the PRs are merged. A patch that does not apply fails
the run and publishes nothing. Their SHA-256s are part of the inputs hash and
are listed in the release notes.

Today there are eleven. `0002` needs `0001`, `0003` needs PR 1944 from
`overlay-prs.txt`, `0004` needs `0003`, `0005` needs `0003` and `0004`,
`0006` needs `0002`, `0003` and `0004`, `0007` needs `0006`, `0009` needs
`0008`, `0010` needs `0008` and `0009`, and `0011` needs `0003`, `0004` and
`0005`; apart from that each is droppable on its own.

`0001` lets the app trust an optional extra CA file,
`/userdata/jetkvm/extra-ca.pem` (PEM, one or more CA certificates). They are
trusted for all outbound TLS from the device, next to the compiled-in public
roots: everything that uses the default HTTP transport (cloud, OIDC, OTA,
downloads, the Tailscale control connection) and the fallback roots (NetBird).
The one exception is MQTT, which stays on the compiled-in roots (known limit).
Without the file the app behaves as upstream.

The file decides which CAs the device trusts, so keep it and `/userdata/jetkvm`
owned by root and not writable by group or others (mode 0600 or 0644). Only a
regular file of at most 1 MiB is read: a symlink, FIFO or directory is
ignored. Certificates that are not CAs, duplicates and ones already compiled
in are skipped; the startup log says how many were added and skipped.

`0002` adds a settings page for that file: the "Additional trusted certificate
authority" section on the cloud settings page (Remote access, JetKVM Cloud). You
paste or upload PEM, the device checks it (subject, issuer, validity on the
device clock, SHA-256, whether each certificate is a CA), and Save writes the
same file atomically with mode 0600, only if the device still reads the text as
the certificates that were shown. One bundle is at most 128 KiB and 16
certificates. The file is read back whenever the page opens, regains focus or
reconnects, so a file placed over SSH shows up there, with the reason for any
entry or file the app ignores. Removal asks for confirmation. The app reads the file
once at startup and has no restart-app action, so a change takes effect after
the device reboots; the page says so and offers "Reboot now" (the existing
reboot RPC). The RPCs (`checkExtraCA`, `getExtraCA`, `setExtraCA`,
`removeExtraCA`) are limited to the web UI role, so admin API tokens cannot
change the trust store. The directory is assumed to be root-controlled; nothing coordinates the page
with a writer over SSH beyond the atomic rename. `0002` reshapes the loader in `extra_ca.go` so the page
and the loader share one parser; that refactor lives inside `0002`, so dropping
`0002` leaves `0001` as it was.

`0003` lets the device start its own cloud enrollment, without a browser
session on the device. `startCloudEnrollment` posts the SHA-256 of a random
in-memory secret to the configured cloud (`POST /devices/enrollments`) and
returns a user code. A signed-in user claims that code in the cloud, and a
background poll (`POST /devices/enrollments/poll`, never faster than the
interval the cloud sent) receives the credential once and stores it as
adoption does: token, owner identity and the cloud's OIDC issuer
(`oidcIssuer` in the approved answer, checked as adoption checks it; without
it the device uses Google). `getCloudEnrollmentState` reports where the
enrollment stands and `cancelCloudEnrollment` stops it. It also ends on
rejection, expiry, a change of the cloud URL, deregistration, factory reset
and an adoption through the browser. The three RPCs need the admin role. It
needs a cloud that serves the two enrollment endpoints (against one that does
not, the start fails and nothing changes) and PR 1944 in `overlay-prs.txt`,
which brings the stored issuer. It adds no page to the device UI.

`0004` sends a still image of the connected computer's screen with the
enrollment, so whoever claims the code in the cloud can see which computer the
device is plugged into. `startCloudEnrollment` takes an optional `sendScreen`
(default true). The image is one frame, at most 640 pixels wide, a JPEG of at
most 64 KiB, sent in the same request as the secret hash and never logged.
Without a video signal nothing is captured, a capture that fails or takes
longer than 5 seconds never fails the enrollment, and
`getCloudEnrollmentState` reports `screenSent`. Known cost: the first capture
makes the native process allocate a snapshot buffer of about 6 MiB that it
keeps until it exits. It needs `0003`, and a cloud that accepts the image.

`0005` shows the enrollment code on the built-in display. While an enrollment
waits for approval the display wakes and shows a "Cloud enrollment" page with
the host of the cloud app (of the cloud API when no app URL is set) and the
user code. When the enrollment ends the display returns to the main screen
and the code is removed. Leaving the page (back caret or swipe) does not
cancel the enrollment, and the page is shown once for each code. The code is
never written to a log. The page is part of the native display code
(`internal/native/eez`), so it needs the native library rebuilt, which the
release build does. It is covered by Go tests only: the page has not been
seen on a device yet. It needs `0003` and `0004`.

`0006` is the web UI for the enrollment. The device's cloud settings page gets
"Request enrollment" under the sign-in adoption: it shows the code with a
countdown and Cancel, reads a waiting code back from the device after a
reload, and reports an approved, rejected, expired or failed request. The
"Send a still image of the connected screen" box (on by default) is passed to
`startCloudEnrollment` as `sendScreen`. The cloud devices page gets "Add
device by code": look the device up by its code, see the image when one was
sent, and add it with an optional name. That page uses the cloud session, so
it works with whichever OIDC provider the cloud is set up for, and it needs a
cloud with the enrollment routes; without them a lookup says so. The device
part ships in `jetkvm_app`, the cloud part in the cloud UI tarball. It needs
`0003` and `0004` for the RPCs and `0002` because both change the same page.

`0007` lists pending devices on the cloud devices page, above the devices of
the account, when the cloud says that it lists them (its
`ENROLLMENT_PENDING_LIST` setting; off by default, and then nothing shows).
Each row has the code, the device ID, when it asked and when it expires, the
screen image (it opens larger), a name field, Approve and Reject. "Approve
selected" approves the chosen rows one after another and names the ones that
failed. The list refreshes every 4 seconds. A row without an image says "No
video signal", also when the sender chose not to send one. It is in the cloud
UI tarball only and needs `0006`.

`0008` reconnects a USB gadget that the target computer left stuck before
"configured". Upstream gives a gadget stuck in `default` one controller rebind
after 15 seconds, and one in `powered`, `attached` or `addressed` nothing.
With the patch, after 60 seconds without a break in those four states the app
cycles the USB pull-up (a soft reconnect). If the computer still does not
configure the gadget it rebinds the USB controller 1 minute later and once
more 5 minutes after that, and 30 minutes after the third attempt it gives up.
It acts only with USB emulation on and while the cable detection reports a
data host; without an answer from the detection it does nothing. It also does
nothing while a virtual medium is mounted or its image cannot be read, and
for 60 seconds after a deliberate USB change. So a gadget stuck in `default`
now waits 2 minutes for its rebind, not 15 seconds. The limits:

- Three attempts for one stuck period. They come back only after a session
  that stayed `configured` for 60 seconds, or after the cable detection
  reported no host for 60 seconds, so a port that flaps gets three in all.
- Six controller rebinds per rolling hour for all automatic recovery together
  (this one, the existing `not attached` watchdog, the keyboard write recovery
  and the broken HID device rebind), because every rebind costs kernel memory
  until the device restarts (upstream issue 1910). One step that has to rebind
  twice with one place left can make it seven. Past the limit the watchdog
  only soft-reconnects. Deliberate changes (USB settings, virtual media mode,
  the emulation switch) are neither counted nor refused.
- One recovery at a time: every recovery path takes the same gate, and each
  step checks USB emulation, the USB state and the medium again under the
  locks that cover it.

In the log (`usb` scope): `USB enumeration stalled; soft-reconnected gadget`
and `USB enumeration stalled; rebound USB device controller` at info, each
with `attempt`; `USB stuck in <state>; automatic reconnect gave up after 3
attempts` once at warn; `USB controller rebind budget used up; recovery only
soft-reconnects until it frees` at warn, once each time the limit is reached.
A step that was refused at the last moment (a medium was mounted, the
computer got through) logs `USB enumeration recovery not needed or not
possible now` at debug and costs no attempt. This patch is untested on
hardware: it is covered by Go tests that run the real poller against a fake
gadget and a fake clock, and the remote-agent test for it
(`ra-usb-enumeration-recovery.spec.ts`) was retimed but not run.

`0009` rebinds the USB controller when a soft reconnect leaves the pull-up
off, and when the cable reads as a charger for a while. In `not attached` the
watchdog cycles the pull-up every 5 seconds. The controller can fail to start
(`failed to enable ep0out` in the kernel log) while the kernel accepts the
request, and upstream's rebinds need the cable detection to report a data
host, so a device whose detection reads a charger (DCP) with a computer on
the cable was never rebound and stayed invisible to it. With the patch every
soft reconnect reads the pull-up (DCTL bit 31 in the controller's debugfs
register dump) 100 ms after the connect, and the watchdog rebinds when it is
still off. A cable that reads as a charger on every poll for 60 seconds in
`not attached` gets a rebind too. A register dump that cannot be read changes
nothing. The limits:

- For these rebinds without a confirmed host: one per 5 minutes and three
  controller rebinds in total, then one warning and no more. A step that has
  to rebind twice counts two, and a bind that fails counts. They come back
  when the gadget stayed `configured` for 60 seconds, or when a cable reading
  that differs from the last steady one has held for 60 seconds. A cable read
  that fails or flickers restores nothing.
- Each of them also counts against the six per hour of `0008`, from the same
  count of what the controller did, and is cut to what the smaller of the two
  limits has left. With the hourly limit used up none is made.
- None is made while a virtual medium is mounted or cannot be read, with USB
  emulation off, once a host has begun to enumerate the gadget, or when a
  deliberate USB change started after the attempt was admitted. These are
  checked under the locks that cover the rebind, by the same guard as in
  `0008`. No full reconfigure follows such a rebind.
- The watchdog's rebinds for a confirmed data host are as upstream and under
  the hourly limit only. A soft reconnect of the stuck recovery (`0008`) that
  leaves the pull-up off goes straight to that recovery's rebind.

In the log: `no USB host session; rebound USB device controller` at info, with
`reason` (`pull-up is still off after soft reconnect` or `no session while the
cable reads as a charger`) and `rebinds`; `USB is still not attached after the
permitted controller rebinds; no more until USB stays configured or the cable
state changes` once at warn; `failed to rebind USB device controller` at warn;
`not rebinding USB device controller` at debug, with what stopped it. The
cable detection is now read on every 500 ms poll, and every soft reconnect
takes 100 ms longer. This patch is untested on hardware. In particular nobody
has confirmed on a device that the pull-up bit reads off after an `ep0out`
failure, or that a rebind then brings the computer back.

`0010` adds a manual reconnect: a "Reconnect" button under the USB emulation
switch in the USB settings, and the RPC `reconnectUsb` (control role). It
cycles the pull-up, and rebinds the USB controller only if the target
computer has not enumerated the gadget 5 seconds later, or at once when the
pull-up stayed off (`0009`). It reports success only for an enumeration it
saw after the reconnect. The button follows the new `getUsbEmulationSetting`
(view role), which is what was asked for, not whether the controller is
bound. The limits:

- It refuses with USB emulation off and while a virtual medium is mounted or
  cannot be read, and checks both again, with the USB state, under the locks
  that cover the rebind. A computer that enumerated during the wait keeps its
  session.
- One at a time. It takes the gate of the automatic recovery (`0008`), so it
  is refused as busy while a recovery runs, and no recovery runs during it.
- A cooldown of 30 seconds after a reconnect, shared by all callers. A
  refusal starts none.
- Its rebind counts against the six per hour of `0008` and is refused when
  they are used up. The limit of `0009` for automatic rebinds without a
  confirmed host does not apply to it and is not charged by it.
- After it the stuck recovery (`0008`) waits its full 60 seconds.

A refusal or failure comes back as error -32006 with the reason in `data`:
`busy`, `cooldown`, `emulation_off`, `medium_mounted`, `shutting_down`,
`rebind_limit` or `not_enumerated`. The page shows them translated (18
locales, written without review by native speakers) and stops waiting after
30 seconds without an answer. In the log: `reconnecting USB on request` at
info with the USB state, `USB soft reconnect failed; rebinding USB device
controller` at warn, and the `rebinding USB gadget to UDC` line of every
rebind. A rebind blocks keyboard and mouse reports for its length. This patch
is untested on hardware: Go tests against a fake gadget and clock, a UI unit
test and the UI builds only. How long a reconnect takes on a device (about 14
seconds at most by the code) and whether a computer always passes through
another state slowly enough to be seen after a pull-up cycle are not known;
if it does not, the reconnect makes one rebind it did not need.

`0011` tells the cloud when the device gives up an enrollment that waits for
approval, so nobody can approve a device that has stopped polling. The device
posts its ID and the enrollment secret to `POST /devices/enrollments/cancel`
when it retires a pending enrollment: on `cancelCloudEnrollment`, a change of
the cloud URL, an adoption through the browser, deregistration, factory reset,
a configuration reset (from the touchscreen or with an update) and any
reboot. The configuration reset and the reboot did not retire a pending
enrollment before; now they do, the reset under the lock the registration
writers hold, the reboot because the secret is only in memory. The request
goes to the cloud the enrollment was made with, once, with a 5 second
deadline, after the enrollment is already gone on the device: nothing waits
for it or fails because of it, and a reboot may cut it short. Nothing is sent
for an enrollment that was approved, rejected, expired or failed. The secret
is not logged; the outcome is one info line (`cloud` scope): `cloud
enrollment withdrawn`, or `cloud enrollment was not withdrawn` with the
status code. It needs a cloud with the cancel route to have an effect. A
cloud without it answers 404, which is logged like any other refusal and
changes nothing: the enrollment then stays pending there until it expires, as
before the patch. It is covered by Go tests only. It needs `0003`, `0004` and
`0005`.

To drop a patch, delete its file (or all of them to remove the fork's only
code). To add or refresh one, commit it on top of upstream `dev`, the
listed PRs and the earlier patches, and run `git format-patch -1`. `git am`
drops the carriage return of a CRLF line, so a patch must not change or sit
within three lines of one (`internal/native/eez/src/ui/screens.h` has some).

## Version

`<Makefile VERSION>-dev<UTC yyyymmddHHMM>`, for example `0.5.13-dev202612211200`.
By semver rules a prerelease is lower than the release it precedes, so the
official release of that version (and anything newer) still wins on update.

## Installing

Copy `jetkvm_app` to the device as `/userdata/jetkvm/jetkvm_app.update` and
reboot, as `dev_deploy.sh -i` does. Check the SHA-256 first.

## Retiring this fork

When upstream has merged the PRs, remove their lines from `overlay-prs.txt`.
When the list is empty and you no longer need a build of `dev`, delete the
three files above and use official releases.

## Trust and operation

- Listing a PR number trusts its author for every future commit to that PR:
  the next run builds whatever its head is then. Each release records the
  exact upstream `dev` and PR head SHAs in its notes (`inputs:` line is their
  hash); check them before installing.
- Publishing only happens on `selfhost`, from the schedule or a manual run,
  and only in a separate job. The build job has read-only permissions.
- GitHub disables scheduled workflows after 60 days without repository
  activity. If builds stop appearing, re-enable the workflow in the Actions
  tab (or start it once by hand).
- The tag `release/<version>` marks the workflow commit on `selfhost`, not
  the merged source, which is never pushed; GitHub's source archive for the
  release is therefore not what was built. The release notes list the exact
  upstream `dev` SHA, each PR head SHA and the merged tree SHA.
- The release is a prerelease so it is never "latest". To find the newest
  build, list releases and take the first (the cloud image needs only the
  direct download URL of a known version).
- Before upload the workflow checks the outputs (`jetkvm_app` is a non-empty
  32-bit ARM ELF containing the version string, the UI tarball has
  `index.html`, checksums match). Upstream's build recipes themselves are not
  patched, so a failure they swallow (for example a gzip error that `find -exec`
  hides) is caught only when it shows up in those checks.
