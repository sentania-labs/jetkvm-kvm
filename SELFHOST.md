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
build fails the run and publishes nothing. If upstream `dev`, every PR head
and the set of patches are unchanged since the last release, nothing is
published. On pull requests the workflow builds without publishing.

## Own patches

`overlay-patches/*.patch` are `git format-patch` files, applied with `git am`
in file name order after the PRs are merged. A patch that does not apply fails
the run and publishes nothing. Their SHA-256s are part of the inputs hash and
are listed in the release notes.

Today there are twelve: `0001` to `0007`, `0011`, `0012` and `0019` to `0021`. The numbers
`0008` to `0010` were three USB reconnect patches, taken out again until there
is more data on the fault they were written for, and `0013` to `0018` are
taken by patches that are not in yet; the numbers are not reused.
`0002` needs `0001`, `0003` needs PR 1944 from `overlay-prs.txt`, `0004`
needs `0003`, `0005` needs `0003` and `0004`, `0006` needs `0002`, `0003` and
`0004`, `0007` needs `0006`, `0011` needs `0003`, `0004` and `0005`, `0012` needs `0003`, `0004` and `0005`, and `0019` needs `0001`, `0005`,
`0006`, `0007`, `0011` and `0012` (it was cut on top of all of them), and `0021` needs `0019` and `0020`;
apart from that each is droppable on its own.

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

`0012` adds a second page to the built-in display, the console page: a still
of the connected computer's screen, 300 by 168 pixels, with the source
resolution under it. The page does not say how old the still is. The setting is "Console page" in the hardware settings, next to the
other display settings (`getConsolePage`, `setConsolePage`, stored as
`console_page`), and it is off by default: then the page does not exist. With
"Show on swipe" a swipe to the right on the home page opens it and a swipe to
the left returns. With "Rotate with the home page" the display alternates
between the two, 15 seconds each, only while the backlight is at its full
level; the rotation waits on every other screen, does not keep the backlight
awake, and goes to the console page only from a home page that was up for a
whole interval, so after a start the home page is seen first. When the
backlight dims or goes off the display returns to the main screen, in both
modes. Anyone at the device sees the picture without signing in; the web UI
does not say so.
The page takes one still each time it comes up and does not follow the screen
while it stays up. With a viewer connected that is a frame of the running
video. With nobody connected the page starts the video as a screenshot does,
takes one frame and stops it again, at most once in 30 seconds; in between it
shows the last still. It does not start the video while a
browser has paused it or while OS Services owns it, and it leaves the HDMI
sleep due when it was due. It says "No signal" when no picture comes and "Not
available" while OS Services has the video.
When a person swipes to the page, or touches it while it is up, the device
sends one Escape key press and release to the connected computer, to wake a
screen that has blanked, and takes the still 1.5 seconds later and one more
2 seconds after that; until the first it keeps the last still or says
"Waking...". This is input to the computer that nobody at a keyboard typed:
Escape can close a dialog or leave a full-screen view there. It is not sent
by the rotation, not with the mode off, not while a session or a VNC viewer
is connected or OS Services has the video, not while USB is not configured
by the computer or its bus is suspended, not with the USB keyboard turned
off, and at most once in 10 seconds. The two stills may start the video
inside the limit of one start in 30 seconds. There is no setting for it; the
action is one constant in `console_page_wake.go` (none, mouse or key).
The enrollment page of `0005` takes the display from the console page when
an enrollment starts, and while the code shows nothing rotates and no still
is taken; when the enrollment ends the display returns to the main screen.
The page is part of the native display code, written by hand in the form of
the generated files and not built with EEZ Studio, and it adds calls to the
native process, so it needs the native library rebuilt, which the release
build does. Known cost: the native process holds about 0.3 MiB more for the
still. The patch also raises the memory pool of the display library from
64 KiB to 128 KiB (`CONFIG_LV_MEM_SIZE_KILOBYTES` in `lvgl_defconfig`): every
screen lives in that pool, the enrollment page of `0005` and this page
together left about 1 KiB of the old one, and the first draw of the home
screen then emptied it, which halts the display on the boot screen with one
thread of the native process at full load. The native process logs at each
start how much of the pool is free (`lvgl memory after the screens`, scope
`diagnostics`, in the app log at the default level) and warns under 16 KiB; a
later patch that adds a screen should check that line. The page logs what it
does under the scope `console_page`: `JETKVM_LOG_DEBUG=console_page` in the
environment of the app shows each showing, still and video start.
It was tested with Go tests against a fake native interface and a fake clock
(also changes during a capture, the enrollment page in both directions and
each rule of the key press), tests of the sampler on the build machine, and
UI unit tests. The build before this one ran on one device in rotate mode at
rotation 270: the home page came first after a start, the rotation and the
return to the main screen on a dim display held, and the key press woke the
computer's screen. The removal of the age text after that has not run on a
device. It needs `0005` for the enrollment page it yields to, and `0003`
and `0004`, whose code and tests it changes next to.

`0019` lets a self-hosted cloud add this device when a signed-in user there
names its address ("Add by address" in the cloud app). It needs the cloud API
fork's patch `0006` with `ENROLLMENT_BY_ADDRESS=true`; without that nothing
calls the new routes. The cloud calls `GET /cloud/pairing`,
`POST /cloud/pairing/start` and `POST /cloud/pairing/complete` on the device's
own web port and has to prove that the user may adopt the device: with the
code that the device then shows on its display and web page, or with its local
password. Only then the device stores the cloud's address and CA (added to the
extra CA file of `0001`, nothing is removed) and requests its own enrollment
from that cloud over TLS, as `0005` does; the cloud claims it at once.

These routes answer without a login. Before proof they store nothing, and a
device with a password shows nothing and tells only whether it is adopted or
has something pending. Five wrong codes end a pairing, password guesses share
the login's limit, and starts are limited to one in 30 seconds and ten an
hour, also across restarts. The call from the cloud is plain HTTP unless the
device serves TLS, so the code or the password crosses the local network in
the clear. A device that was never set up can be added with the code and may
get a local password in the same step; its setup page shows the code, so on
such a device the code does not prove that someone stands at it (anyone on
its network can already set such a device up). "Request enrollment" ends a
pairing that nobody has proven. Adoption from the device's page and
enrollment by user code work as before; an adoption that finds another cloud
stored meanwhile answers 409 and stores nothing. Its end-to-end spec is
`ui/e2e/enrollment-by-address.spec.ts`, read-only unless
`JETKVM_ALLOW_PAIRING=1`; run it with `JETKVM_DEVICE_SSH=0` and without
`BASELINE_BINARY_PATH` on a device in use. It has not run on a device or
against a real cloud.

`0020` fixes a data race in the time sync: whether the clock was set is read
from other goroutines while the sync loop writes it. `0021` is the first to
read it that way. The history patch `0018`, when it comes in, needs the same
fix and must not carry it a second time.

`0021` lets an enrollment by user code (`0005`) wait for days. The device
takes a lifetime of up to 7 days from the cloud; the cloud API fork's patch
`0007` makes 48 hours the default there. Update the devices before the cloud,
or keep the cloud at `ENROLLMENT_TTL_SECONDS=900` until they are: a device
without this patch refuses an enrollment that lives longer than 25 hours.

- The pending enrollment is kept in `/userdata/jetkvm/cloud-enrollment.json`
  (mode 0600: the device's secret for polling, the code, the cloud it was
  asked from, the expiry) and goes on after a restart of the app or a reboot.
  A reboot no longer withdraws it. It is resumed only for the cloud it was
  made for and never on an adopted device, and until the clock is set the
  device lets the cloud's answer decide whether it has expired.
- Every end removes the file: approved, rejected, expired, cancelled, unknown
  to the cloud, another cloud URL, adoption, deregistration, config reset and
  factory reset. When storage refuses, the RPC that asked says that the
  enrollment may return after a restart, and the device tries again every
  minute.
- The device polls at the cloud's interval for 15 minutes, then once a
  minute, and waits as long as the cloud says after a `429`.
- The page with the code leaves the display by touch or after 15 minutes.
  The home screen then shows the code for as long as the enrollment waits;
  with an IPv6 address shown it takes the place of the MAC address. The
  screen without a network does not show it.
- While an enrollment waits, the device answers "pending" to a cloud that
  wants to add it by address (`0019`). That can now last days; Cancel on the
  device ends it. An enrollment made by address keeps its short life, is not
  stored and shows no code.
- Its end-to-end spec is `ui/e2e/enrollment-lifetime.spec.ts`. It has not run
  on a device; neither has the patch.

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
