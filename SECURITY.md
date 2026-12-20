# Security policy

Bellwether sits between AI agents and model providers and handles API keys, so security reports are taken seriously.

## Reporting a vulnerability

Please **do not open a public issue** for a security problem.

Report it privately through GitHub: open the **Security** tab of this repository and choose **Report a vulnerability**. Include what you found, how to reproduce it, and which version you tested.

You can expect an acknowledgement within a few days. This is a small project, so fixes are handled as quickly as one maintainer can manage; you will be told what the plan is and credited in the fix if you want to be.

## Supported versions

Only the latest release receives security fixes. Please upgrade before reporting, if you can.

## What is in scope

- Bypassing authentication or the rate limit on wrong keys.
- A read key being able to make provider calls, or a gateway key being able to read the API.
- Leaking provider keys, Bellwether keys, prompts or replies (none of these should be stored or logged).
- Ways to make Bellwether block or slow calls that it was configured to allow.
- Vulnerabilities in the dashboard (for example script injection past the content-security policy).

## Good to know

- Bellwether stores only SHA-256 hashes of its own keys and never stores provider keys.
- It speaks plain HTTP; run it behind a TLS reverse proxy and keep the admin port (`BELLWETHER_ADMIN_LISTEN`) private.
- Dependencies and the Go standard library are scanned with `govulncheck` on every push.
