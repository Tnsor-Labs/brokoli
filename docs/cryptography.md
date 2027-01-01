# Cryptography, and what a quantum computer changes

A large quantum computer breaks the public-key algorithms in common use: RSA,
and everything built on elliptic curves or Diffie-Hellman. It does much less to
AES-256 and SHA-256, for which no practical attack is known. Nobody has such a
computer today. Two things follow from that:

- **Traffic matters now.** Somebody can record encrypted traffic today and
  decrypt it once the computer exists. What helps is a *hybrid* key exchange,
  which is as strong as the stronger of its two parts: X25519, and the
  post-quantum ML-KEM-768.
- **Signatures matter later.** To forge one, the computer has to exist while the
  signature is still trusted.

This page says what Brokoli uses, what is covered, and what depends on your
setup.

## What Brokoli uses

| For | Algorithm | Against a quantum computer |
|---|---|---|
| Passwords and secrets of connections, secret variables | AES-256-GCM, in an [envelope](adr/051-envelope-encryption.md) that names its format and its key | No practical attack known |
| Sessions | HMAC-SHA256 (JWT `HS256`) | No practical attack known, with a secret of 32 random bytes or more |
| Access of tasks and workers to a run's data | HMAC-SHA256, with a version in the token | The same |
| Webhooks that Brokoli sends for agents | HMAC-SHA256, with a version in the header | The same |
| Tokens of agents in the database | SHA-256 of the token | No practical attack known |
| Passwords of accounts | bcrypt | A weak password is guessed without a quantum computer too |
| Plugins, drivers and task bundles | SHA-256 of the file | No practical attack known. Who published the file rests on HTTPS |

Public-key signatures are only used where another service asks for them: to sign
in with a Google service account (RSA), with an SSH key on an SFTP server, or
with a key that a driver takes. That service decides which algorithms it accepts.

## Connections that Brokoli opens

These offer a hybrid key exchange first, and use it when the other side has it:

| Connection | Key exchange offered | |
|---|---|---|
| HTTPS: API nodes, webhooks, object stores, catalogs | `X25519MLKEM768`, `SecP256r1MLKEM768` | Tested |
| PostgreSQL for the metadata, with TLS | the same | Tested |
| SFTP | `mlkem768x25519-sha256` | Tested |

*Tested* means that the test suite connects to a server that accepts nothing
else, so a change that takes the hybrid away fails the build.

If the other side has no hybrid, the connection is made with a classical one, as
before. Brokoli does not refuse it and does not report it.

These are not covered by a test:

- **Database connections of pipelines.** Most drivers use the same TLS library
  and its defaults. A [native driver](native-drivers.md) brings its own. Some
  are only encrypted when you ask for it: [encrypted database
  connections](encrypted-connections.md).
- **What your code opens.** A `code` or `bash` step uses the TLS of its Python,
  its Node or its system.
- **The SDKs.** They use the TLS of the Python, Node or Java that runs them.
  Python and Node take it from OpenSSL, which has ML-KEM from version 3.5.

## Connections to Brokoli

Brokoli serves plain HTTP, and [a proxy in front of it](behind-a-proxy.md) adds
TLS. **So the key exchange of your users is the one of your proxy.** nginx has
the hybrid when it is built with OpenSSL 3.5 or later and `ssl_ecdh_curve` is not
set, or names `X25519MLKEM768`. `nginx -V` prints the version of OpenSSL.

Ask your server, with OpenSSL 3.5 or later on your own machine:

```bash
openssl s_client -connect brokoli.example.com:443 -groups X25519MLKEM768 </dev/null
```

It prints `Negotiated TLS1.3 group: X25519MLKEM768` when the server has the
hybrid, and `handshake failure` when it does not.

**With a CDN there are two connections.** The one from your users to the CDN,
which is what the command above tests, and the one from the CDN to your proxy.
The second crosses the internet as well. Test it by connecting to your proxy's
own address:

```bash
openssl s_client -connect 192.0.2.10:443 -servername brokoli.example.com -groups X25519MLKEM768 </dev/null
```

Between the proxy and Brokoli, and between Brokoli and its database, use TLS
unless both are on the same machine or in a network that you trust. Without an
`sslmode` in the address of the PostgreSQL database, Brokoli requires TLS.
`sslmode=disable` turns it off, and then the passwords in it are protected only
by the encryption in the table above.

## What is not encrypted by Brokoli

Rows, files, logs and previews of runs are stored as they are, in the database
and in the folder or bucket of the artifacts. Encrypt the disk or the bucket if
they need it. Such encryption uses AES, so the table above applies to it too.

## What comes next

- **Keys and formats can be replaced.** Encrypted fields, data tokens and webhook
  signatures all name their format, so a new one can be added next to the old.
- **Post-quantum signatures** (ML-DSA, FIPS 204) are in Go from version 1.27.
  Brokoli is built with 1.26. The first use would be signed plugins.
