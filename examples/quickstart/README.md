# Quickstart

A ~50-line tour of the ggscale Go SDK.

```sh
make up                                  # in repo root
export GGSCALE_API_KEY=<key from control panel>
cd sdk-go && go run ./examples/quickstart
```

Expected output: one or more `#1  user=…  score=…` lines.

On a fresh stack, signup needs a manual email-verification round-trip — open Mailpit at <http://localhost:8025>, copy the 6-digit code, and POST the email, the code and the signup password to `/v1/auth/verify` (`{"email":…,"code":…,"password":…}`).
