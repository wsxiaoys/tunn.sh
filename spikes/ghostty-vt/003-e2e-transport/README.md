# 003 — e2e-transport

**Question:** Given a Kitty graphics APC burst (chunked transmission with
`m=1` … `m=0`, total payload larger than a single chunk/frame), when it goes
through our mux path, then does it arrive **byte for byte** and **without
blocking**?

This is independent of the engine choice: Kitty graphics payloads are large
base64 APC sequences, and whether they survive the transports is a separate
question that can be answered today.

## How

A throwaway test file was added — **no production code changed**:

- `internal/muxer/kittygraphics_transport_test.go` — the whole spike.

It covers the two transports in `internal/muxer/`:

- **rex** (`rexStream`, `internal/muxer/rex_stream.go`): every live byte passes
  through `rexAPCStripper` (`rex_framing.go`), the only layer that parses APC
  sequences `ESC _ … ESC \`. A Kitty graphics APC body starts with `G`, so it
  must be forwarded untouched while our own nonce-tagged metadata APCs
  (`ESC _ rex1;<nonce>;<json> ESC \`) are stripped. Tested at every split
  boundary (byte-by-byte and by chunks) and end-to-end through a live
  `rexStream` over a fake rex server.
- **hc** (`hcStream`, `internal/muxer/hc_proto.go`): terminal output rides in
  DATA frames with no APC parsing; pushed through a live `hcStream` over a fake
  herdr server.

The burst is a real chunked Kitty transmission: `ESC _ G a=T,f=32,s=W,v=H,i=1,
q=2,m=1;<b64> ESC \` … `ESC _ G m=0;<b64> ESC \`, with 4096-character base64
chunks so it spans many APCs.

```sh
cd <repo> && go test ./internal/muxer -count=1 -run 'KittyGraphics|KittyBurst|RexAPCStripper' -v
```

## Evidence — test names + passing output

```
=== RUN   TestRexAPCStripperPassesKittyGraphicsBurst
--- PASS: TestRexAPCStripperPassesKittyGraphicsBurst (0.01s)
=== RUN   TestRexAPCStripperKeepsKittyWhileStrippingNonceAPC
--- PASS: TestRexAPCStripperKeepsKittyWhileStrippingNonceAPC (0.00s)
=== RUN   TestRexAPCStripperOversizedSingleAPC
    kittygraphics_transport_test.go:154: oversized single APC (1398142 bytes > rexAPCMaxBytes=1048576) forwarded verbatim; nonce stripping skipped
--- PASS: TestRexAPCStripperOversizedSingleAPC (0.02s)
=== RUN   TestRexStreamPassesKittyGraphicsBurst
    kittygraphics_transport_test.go:234: rexStream delivered 87611 bytes (kitty burst) through 59 frames of 1500 bytes
--- PASS: TestRexStreamPassesKittyGraphicsBurst (0.00s)
=== RUN   TestRexStreamKittyBurstMaxLossless
    kittygraphics_transport_test.go:259: rexStream delivered 350331 bytes (kitty burst) through 234 frames of 1500 bytes
    kittygraphics_transport_test.go:265: 256KiB burst: 350331 bytes round-tripped, equal=true (liveBuf cap 4194304)
    kittygraphics_transport_test.go:259: rexStream delivered 1401211 bytes (kitty burst) through 935 frames of 1500 bytes
    kittygraphics_transport_test.go:265: 1MiB burst: 1401211 bytes round-tripped, equal=true (liveBuf cap 4194304)
    kittygraphics_transport_test.go:259: rexStream delivered 5604733 bytes (kitty burst) through 3737 frames of 1500 bytes
    kittygraphics_transport_test.go:265: 4MiB burst: 5604733 bytes round-tripped, equal=true (liveBuf cap 4194304)
--- PASS: TestRexStreamKittyBurstMaxLossless (0.15s)
=== RUN   TestHCStreamPassesKittyGraphicsBurst
    kittygraphics_transport_test.go:313: hcStream delivered 87611 bytes (kitty burst) verbatim through 59 frames of 1500 bytes
--- PASS: TestHCStreamPassesKittyGraphicsBurst (0.00s)
PASS
ok  	tunn.sh/internal/muxer	0.190s
```

Full-package gate:

```
$ go test ./internal/muxer -count=1
ok  	tunn.sh/internal/muxer	0.377s
```

## Findings

- **Byte-exact, both transports.** The rex stripper forwards a Kitty graphics
  burst unchanged at every chunk boundary (`1,2,3,5,7,13,64,511,512,4096` and
  whole-buffer feeds), and it still strips the interleaved nonce metadata APC.
  A full `rexStream` and a full `hcStream` each round-tripped the burst exactly.
- **No blocking.** Every read completed well under the 10 s deadline, including
  the 3,737-frame rex run.
- **Max lossless burst observed:** **5,604,733 bytes** (a 4 MiB RGBA payload,
  1024×1024, chunked at 4096 base64 chars) round-tripped exactly through
  `rexStream`; 87,611 bytes through `hcStream` (the test only pushes that size,
  not a limit).
- **`rexAPCMaxBytes = 1 MiB` is a *strip-eligibility* ceiling, not a corruption
  one.** A single APC body over 1 MiB is flushed verbatim and the stripper
  returns to "normal" state; the byte stream is **not** mangled (asserted:
  a 1,398,142-byte single APC survives equal). The consequence is only that a
  nonce-tagged metadata APC over 1 MiB would no longer be stripped. Kitty
  graphics chunks are far below this, so it does not bite Kitty.
- **`rexLiveBufMaxBytes = 4 MiB` caps *buffered, unread* live bytes** on the
  client stream; if the client reader lags a producer by more than 4 MiB, the
  oldest bytes are dropped. In these tests the reader keeps up, so even the
  5.6 MiB burst is lossless — but a slow client draining a fast image dump is
  the realistic risk, and it is a property of the stream buffer, not of APC
  handling.

## Verdict: VALIDATED

A chunked Kitty graphics APC burst crosses both mux transports byte for byte
and does not block. No APC mangling and no deadlock were found; the only limits
are the rex strip-eligibility ceiling (1 MiB per APC) and the client's 4 MiB
unread-buffer cap, neither of which is hit by real Kitty graphics.

### What worked
- rex APC stripper passes Kitty APCs through at every split boundary while
  stripping our nonce APCs; live `rexStream` and `hcStream` round-trip exactly.

### What didn't
- Nothing corrupted or blocked. Two documented ceilings (1 MiB strip ceiling,
  4 MiB unread buffer) are recorded above.

### Surprises
- The 4 MiB unread-buffer cap means losslessness is a function of the reader
  keeping up, not an absolute stream guarantee — worth knowing before dumping
  large images at a slow client.

### Recommendation for the real build
- Keep APC bursts below the 4 MiB unread-buffer back-pressure point (Kitty's own
  4096-byte chunking already does), and treat the 1 MiB APC strip ceiling as a
  Rex-metadata concern only, not a Kitty graphics one.
