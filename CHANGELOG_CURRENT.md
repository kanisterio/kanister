# Release Notes

## 0.121.0

## New Features

<!-- releasenotes/notes/conditional-phase-execution-b783ae3f5735dfb0.yaml @ b'7251e49afb096381f1fb2fa72f5ddb62f03a3c59' -->
* Added an optional `if` field to phases and the `deferPhase` that runs the phase only when its template evaluates to `true`.

<!-- releasenotes/notes/pre-release-0.121.0-3b8bd6f1a2b437e3.yaml @ b'24b1b2ac8186c6d89987e6db0cdb814938c5d554' -->
* Added support for conditional phase execution in ActionSets [https://github.com/kanisterio/kanister/pull/4226](https://github.com/kanisterio/kanister/pull/4226)

## Bug Fixes

<!-- releasenotes/notes/pre-release-0.121.0-3b8bd6f1a2b437e3.yaml @ b'24b1b2ac8186c6d89987e6db0cdb814938c5d554' -->
* Fixed logger settings to be synchronized with the logging configuration [https://github.com/kanisterio/kanister/pull/4249](https://github.com/kanisterio/kanister/pull/4249)

<!-- releasenotes/notes/pre-release-0.121.0-3b8bd6f1a2b437e3.yaml @ b'24b1b2ac8186c6d89987e6db0cdb814938c5d554' -->
* Fixed the S3 region lookup in `objectstore` to honour the proxy and default timeouts when `SkipSSLVerify` is set [https://github.com/kanisterio/kanister/pull/4271](https://github.com/kanisterio/kanister/pull/4271)

<!-- releasenotes/notes/pre-release-0.121.0-3b8bd6f1a2b437e3.yaml @ b'24b1b2ac8186c6d89987e6db0cdb814938c5d554' -->
* Fixed `PostgresDB.Ping` succeeding against the temporary init server of Bitnami images [https://github.com/kanisterio/kanister/pull/4286](https://github.com/kanisterio/kanister/pull/4286)
