# Photo animation 0.5 positive interoperability probe

This is a test-branch probe, not a service or a general upload validator.
The `corpus` has 34 synthetic fixtures (15 APNG, 10 animated WebP, five
PNG, four static WebP). The embedded allowlist pins each file and its
expected report. SHA-256 of the name-sorted lines `<sha256>  <name>\n`
is `ca4f118b6716409adcb1eafed0e590ef0cc5e260c34ea817a8c2a5e985b763ef`.

The checker sends each pinned input exactly once to the Worker with no
arguments. It requires a clean exit, empty stderr, one full output and
exact framing. Animation bodies must equal their inputs byte for byte;
this covers single-frame animations, loop settings and APNG posters where
present in the inputs. Static bodies must decode at the expected size,
drop the specified synthetic markers, and preserve alpha at the Worker's
8-bit output precision. The three oriented WebP cases additionally check
the ICC conversion report and clockwise pixel placement using an
orientation signature, not exact RGB equality or an image-quality claim.

From `db/photo-worker`, the checker-only tests run without libvips and
without starting a Worker:

```sh
CGO_ENABLED=0 go test ../../probes/animation05/check{,_test}.go
```

The CI jobs build the pinned pilot Worker with libvips >= 8.16 and log
the results and totals without retaining media output.
