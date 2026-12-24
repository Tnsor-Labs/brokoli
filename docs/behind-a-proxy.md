# Behind a proxy

Behind a reverse proxy or a load balancer, every connection to Brokoli comes
from the proxy. Tell Brokoli which addresses are your proxies, and it reads the
caller's own address from the `X-Forwarded-For` header that they send:

```bash
BROKOLI_TRUSTED_PROXIES=10.0.0.0/8,192.0.2.7 brokoli serve
```

The value is a list of IP addresses and CIDR ranges, separated by commas.
Brokoli does not start if an entry is neither.

## What it changes

| | Without the setting | With it |
|---|---|---|
| Rate limits | Everyone behind the proxy shares one limit, also for signing in (3 requests a second) | Each caller has their own |
| `IP` of an audit entry | The proxy's address | The caller's address |
| Recorded sign-in attempts | The proxy's address | The caller's address |

Without the setting Brokoli does not use the header, because any caller can
send one with any address in it. What the header said is kept in the audit
entry's metadata as `forwarded_for`, for you to read as a claim and not as a
fact.

An IPv6 caller is counted by its /64 network, since one caller usually has that
many addresses.

## Which addresses to list

List every proxy that a request passes through, not only the last one. Brokoli
reads the header from right to left, skips the addresses in your list, and takes
the first one that is not. If a proxy is missing, that proxy is taken for the
caller, and its callers share a limit again.

**nginx on the same machine.** Trust the local addresses:

```bash
BROKOLI_TRUSTED_PROXIES=127.0.0.1,::1
```

```nginx
location / {
    proxy_pass http://127.0.0.1:8080;
    proxy_set_header Host $host;
    proxy_set_header X-Forwarded-For $proxy_add_x_forwarded_for;
    proxy_set_header X-Forwarded-Proto $scheme;
    proxy_http_version 1.1;
    proxy_set_header Upgrade $http_upgrade;
    proxy_set_header Connection "upgrade";
}
```

**An ingress in Kubernetes.** Trust the range that your cluster gives to pods.
Any pod in that range can then claim any address, so list the ingress's own
range if it has one.

**A CDN in front of your proxy.** Also list the ranges that the CDN publishes,
such as [Cloudflare's](https://www.cloudflare.com/ips/). They change from time
to time.

Do not list a range that callers can connect from, such as `0.0.0.0/0`: they
could then choose the address that Brokoli sees.

## Check it

Fail a sign-in from a machine outside, and read the `IP` of the newest
`auth.login` entry in the audit log, or in the `login_attempts` table. It should
be the address of that machine. If it is the address of a proxy, add that proxy
to the list.
