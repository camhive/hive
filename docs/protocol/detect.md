# Hive ↔ detector sidecar protocol

Protocol version **1**. Decided in
[ADR-0025](../adr/0025-object-detection-persons-first.md), decisions 2, 3
and 7. The sidecar's source is in [`detect/`](../../detect). This document
is the contract: a client is written from it alone.

`camhive-detect` decodes one keyframe or one JPEG and runs the object
detector on it. It speaks over its own stdin and stdout, one request at a
time, and has no other channel: no socket, no file, no argument that
changes its behaviour.

## Process

```
camhive-detect MODEL
```

`MODEL` is the path of the model without its extension; the sidecar reads
`MODEL.param` and `MODEL.bin`. The caller has checked both files (their
SHA-256 is in the bundle's manifest); the sidecar does not. `camhive-detect
--version` prints `camhive-detect <version> protocol <n>` and exits with 0.

| Stream | Use |
|---|---|
| stdin | requests |
| stdout | the ready message, then one answer per request, in order |
| stderr | text for the log, one line per message, never needed to follow the protocol |

The sidecar's life:

1. It loads the model and runs the self-test below once; a failure is a
   failed start.
2. It confines itself (Linux: `PR_SET_NO_NEW_PRIVS`, Landlock where the
   kernel has it, seccomp). When that fails it exits with 1; it never
   serves unconfined.
3. It runs the self-test again, now confined. So a C library or a kernel
   with which it cannot work under the filter shows here, as an exit with 1
   or a `SIGSYS`, and not in service.
4. It writes the **ready message**. A client waits for it before it sends
   anything, with a deadline of its own.
5. It answers requests until stdin ends.

The client keeps one request in flight. More would only wait in the pipe.
There is no cancel: a client that does not want to wait any longer kills
the process. The sidecar has no timeout of its own.

| Exit code | Meaning |
|---|---|
| 0 | stdin ended between two requests, or nobody reads stdout any more |
| 1 | start failed: arguments, model or confinement; stderr has the reason; nothing was written to stdout |
| 2 | the request stream is broken: a length out of range, or stdin ended inside a request |
| 3 | internal failure, out of memory among them; an answer with `internal` came first where one could still be written |

Any other end (a signal) is a crash.

Once confined, two classes of system calls are denied on Linux:

- `execve`, `execveat`, `fork`, `vfork`, `clone`, `clone3`, `socket`,
  `connect`, `bind`, `open`, `openat`, `openat2`, `creat`, `ptrace`,
  `process_vm_readv`, `process_vm_writev`, `bpf`, `io_uring_setup`,
  `mount`, `unshare`, `setns`, `kexec_load`, `init_module` and
  `finit_module`, and every 32-bit system call, end the process with
  `SIGSYS`. A healthy sidecar makes none of them, so a client logs this
  signal after the ready message as a possible attack.
- Every other call that is not needed fails with `EPERM`, and the sidecar
  goes on.

## Bytes

All integers are unsigned and **big-endian**. Both directions use the same
frame: a 4-byte length, then that many bytes. The length does not count
itself.

### Request

| Offset | Size | Field |
|---|---|---|
| 0 | 4 | length of the rest: 12 + payload size |
| 4 | 4 | request id, chosen by the client, 1 to 2³²−1; 0 is not allowed |
| 8 | 1 | type: 1 detect, 2 self-test |
| 9 | 1 | codec: 1 H.264, 2 H.265, 3 JPEG; 0 for a self-test |
| 10 | 1 | size limit: 1 sub stream, 2 full; 0 for a self-test |
| 11 | 1 | crop class: 0 for the best box of any class, *n* for the best box of the *n*-th class of `classes` in the ready message, counted from 1; 0 for a self-test |
| 12 | 4 | reserved, 0 |
| 16 | … | payload: 1 to 8 388 608 bytes (8 MiB); empty for a self-test |

So the length is 12 for a self-test and 13 to 8 388 620 for a detect
request.

The size limits, for the picture's coded size, in either orientation:

| Value | Long side at most | Short side at most | For |
|---|---|---|---|
| 1 | 1920 | 1088 | keyframes of a sub stream |
| 2 | 3840 | 2160 | everything else |

**Payload for H.264 and H.265.** One access unit as an Annex-B byte stream
(start codes of 3 or 4 bytes): the parameter sets (H.264: SPS and PPS;
H.265: VPS, SPS and PPS), then all slices of one IDR picture, or for H.265
one IDR, CRA or BLA picture. Other NAL units (SEI, access unit delimiters,
filler) may be there and are ignored. Progressive video, 8 bits per
sample; grey, 4:2:0, 4:2:2 or 4:4:4, or planes of G, B and R (what the
parity check in `tools/detectparity` sends). Nothing carries over from one
request to the next, so the parameter sets are in every payload.

**Payload for JPEG.** One JPEG file, baseline or progressive, grey or
YCbCr, as cameras answer a snapshot request.

### Answer

| Offset | Size | Field |
|---|---|---|
| 0 | 4 | length of the rest: 4 + *J* + crop size |
| 4 | 4 | *J*, length of the JSON text |
| 8 | *J* | one JSON object, UTF-8 |
| 8 + *J* | … | the crop as raw RGB, or nothing |

An answer is never longer than 1 MiB. A client treats a longer length, a
*J* that does not fit or JSON it cannot read as a broken sidecar and kills
it. The same holds for an answer whose `id` is not the one of the request in
flight: the two have lost step, and no later answer can be trusted. The
exceptions are `bad_length` and `internal`, whose `id` can be 0. When stdout ends inside a frame,
the frame is dropped and the end is a crash, whatever the exit code.

New fields may be added to the JSON without a new protocol version; a
client ignores fields it does not know. Anything else that changes raises
the version.

## The ready message

An answer frame with `id` 0, sent once, before anything else:

```json
{
  "id": 0,
  "status": "ready",
  "protocol": 1,
  "version": "0.1.0",
  "model": "nanodet_plus_m_320.ncnn",
  "codecs": ["h264", "h265", "jpeg"],
  "classes": ["person", "bicycle", "car"],
  "min_score": 0.2,
  "confinement": {"no_new_privs": true, "landlock": 6, "seccomp": true}
}
```

(`classes` is shortened here; today it has COCO's 80 names.)

| Field | Meaning |
|---|---|
| `protocol` | this document's version. A client that does not know it kills the sidecar and does without. |
| `version` | the sidecar's build, for logs |
| `model` | the file name of `MODEL` |
| `codecs` | what this build decodes; a codec of this protocol (1 to 3) that is not listed is answered with `unsupported`; any other number is a `bad_request` |
| `classes` | the model's class names, in the order that the request's crop class counts |
| `min_score` | the lowest score the sidecar reports |
| `confinement` | what is in force. `landlock` is the kernel's Landlock ABI version, or 0 where the kernel has none; the two others are always true on Linux. **A client must refuse a ready message with `"seccomp": false`**: it kills that sidecar and does without. Only a test build says so |

## Answers to a request

Every answer carries the request's `id` and a `status`:

| `status` | Meaning | Client |
|---|---|---|
| `ok` | the picture was judged, or the self-test passed | uses it |
| `no_decision` | this picture could not be judged. It says nothing about whether a person is there. | tries the next picture |
| `error` | the request or the sidecar is at fault, not the picture | logs it; restarts the sidecar where the table below says it exits |

### `ok` to a detect request

```json
{
  "id": 7,
  "status": "ok",
  "width": 640,
  "height": 360,
  "detections": [
    {"class": "person", "score": 0.6631, "box": [0.1234, 0.2, 0.2468, 0.9]},
    {"class": "bicycle", "score": 0.3127, "box": [0.1301, 0.55, 0.2609, 0.95]}
  ],
  "crop": {"detection": 0, "width": 57, "height": 302}
}
```

- `width`, `height`: the decoded picture in pixels, after the cropping the
  stream asks for.
- `detections`: highest score first, at most 100, possibly empty. Overlaps
  are already suppressed within a class (IoU 0.5), not between classes.
  - `class`: a name from `classes`.
  - `score`: 0 to 1, rounded to 4 decimals, never below `min_score`.
    **The sidecar applies no threshold for "this is a person"**; that is
    the client's (ADR-0025 starts with 0.45).
  - `box`: left, top, right, bottom as fractions of the width and the
    height, from the top left corner, each 0 to 1, rounded to 4 decimals.
    A box or score that is not a finite number is left out.
- `crop`: absent when `detections` has no box of the asked crop class, and
  then no bytes follow the JSON. Otherwise `detection` is the index of the
  cropped box in `detections`: the first of the asked class, also when
  others of it have the same score. `width` × `height` × 3 bytes follow the
  JSON: rows from top to bottom, pixels from left to right, one byte each
  of R, G and B, no padding. The crop is the box grown by a fifth of its
  width and height around its centre, cut at the picture's edges, and
  scaled down, never up, to at most 320 pixels on its long side.

### `ok` to a self-test

```json
{"id": 8, "status": "ok"}
```

The self-test decodes one built-in H.264 keyframe, one built-in H.265
keyframe and one built-in JPEG of the same synthetic test picture with the
code a detect request uses, checks their colours, runs the model on each
and compares what it says with the recorded answer. It takes about as long
as three requests. A client sends it once after the ready message and uses
the sidecar only after `ok`.

### `no_decision`

```json
{"id": 7, "status": "no_decision", "code": "decode_failed", "message": "h264: Invalid data found when processing input"}
```

| `code` | When |
|---|---|
| `not_keyframe` | no IDR, CRA or BLA slice in the payload, or a parameter set is missing |
| `too_large` | the SPS or the JPEG header announces a picture above the request's size limit; nothing was decoded, and nothing was allocated for that size |
| `decode_failed` | damaged, truncated or incomplete data, more than 700 NAL units, a parameter set or JPEG header that makes no sense, or more than one picture. A picture with a missing or broken part is never judged. |
| `unsupported` | a picture this build cannot judge: more than 8 bits per sample, interlaced H.264, a JPEG that is neither grey nor YCbCr, a short side under 64 pixels, or one of the three codecs that is not in `codecs` |

`message` is for the log. Its text may change at any time.

### `error`

```json
{"id": 9, "status": "error", "code": "bad_request", "message": "unknown codec 9"}
```

| `code` | When | Then |
|---|---|---|
| `bad_request` | a header field out of range (id 0, unknown type, codec or size limit, crop class beyond `classes`, reserved bytes not 0), a detect request without payload or a self-test with one | the request was read to its end; the sidecar serves the next one |
| `self_test_failed` | the self-test's answer is not the recorded one | the sidecar serves on, but should not be used |
| `bad_length` | the length is under 12 or over 8 388 620; `id` is 0, because nothing after the length was read | exits with 2 |
| `internal` | out of memory, or the model run failed | exits with 3 |

When stdin ends inside a request, the sidecar exits with 2 without an
answer.

## Example

A self-test with id 1, and its answer:

```
client   00 00 00 0c  00 00 00 01  02 00 00 00  00 00 00 00
sidecar  00 00 00 1a  00 00 00 16  7b 22 69 64 22 3a 31 2c … 7d
                                   {"id":1,"status":"ok"}
```
