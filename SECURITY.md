# Security policy

## Reporting a vulnerability

Email **security@payzum.com** with a description and, if possible, a minimal
reproduction. Do not open a public issue for a security report.

You can expect an acknowledgement within two business days and a remediation
plan within ten. Please give us a reasonable window to ship a fix before any
public disclosure.

## Scope

This SDK verifies payment webhooks and handles monetary amounts. Reports that
matter most:

- A signature that verifies when it should not, or a payload that is accepted
  for the wrong webhook family.
- A replay that is accepted outside the 10-minute window.
- An amount that is rounded, truncated or otherwise altered between the wire and
  the caller.
- A retry that can duplicate a charge.

## Supported versions

The latest minor release receives security fixes.
