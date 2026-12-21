(authentication)=
# Remote API authentication

Remote communications with the Incus daemon happen using JSON over HTTPS.

To be able to access the remote API, clients must authenticate with the Incus server.
The following authentication methods are supported:

- {ref}`authentication-tls-certs`
- {ref}`authentication-openid`

(authentication-tls-certs)=
## TLS client certificates

When using {abbr}`TLS (Transport Layer Security)` client certificates for authentication, both the client and the server will generate a key pair the first time they're launched.
The server will use that key pair for all HTTPS connections to the Incus socket.
The client will use its certificate as a client certificate for any client-server communication.

To cause certificates to be regenerated, simply remove the old ones.
On the next connection, a new certificate is generated.

### Communication protocol

The supported protocol must be TLS 1.3 or better.

It's possible to force Incus to accept TLS 1.2 by setting the `INCUS_INSECURE_TLS` environment variable on both client and server.
However this isn't a supported setup and should only ever be used when forced to use an outdated corporate proxy.

All communications must use perfect forward secrecy, and ciphers must be limited to strong elliptic curve ones (such as ECDHE-RSA or ECDHE-ECDSA).

Any generated key should be at least 4096 bit RSA, preferably 384 bit ECDSA.
When using signatures, only SHA-2 signatures should be trusted.

ML-DSA certificates are also supported when Incus is built with Go 1.27 or later.
Their private key must be stored in the seed-only format, which OpenSSL produces with `-provparam ml-dsa.output_formats=seed-only`.

Since we control both client and server, there is no reason to support
any backward compatibility to broken protocol or ciphers.

(authentication-trusted-clients)=
### Trusted TLS clients

You can obtain the list of TLS certificates trusted by an Incus server with [`incus config trust list`](incus_config_trust_list.md).

Trusted clients can be added in either of the following ways:

- {ref}`authentication-add-certs`
- {ref}`authentication-token`

The workflow to authenticate with the server is similar to that of SSH, where an initial connection to an unknown server triggers a prompt:

1. When the user adds a server with [`incus remote add`](incus_remote_add.md), the server is contacted over HTTPS, its certificate is downloaded and the fingerprint is shown to the user.
1. The user is asked to confirm that this is indeed the server's fingerprint, which they can manually check by connecting to the server or by asking someone with access to the server to run the info command and compare the fingerprints.
1. The server attempts to authenticate the client:

   - If the client certificate is in the server's trust store, the connection is granted.
   - If the client certificate is not in the server's trust store, the server prompts the user for a token.
     If the provided token matches, the client certificate is added to the server's trust store and the connection is granted.
     Otherwise, the connection is rejected.

It is possible to restrict a TLS client's access to Incus via {ref}`authorization-tls`.
To revoke trust to a client, remove its certificate from the server with [`incus config trust remove <fingerprint>`](incus_config_trust_remove.md).

(authentication-tls-jwt)=
#### Using `JSON Web Token` (`JWT`) to perform TLS authentication

As an alternative to directly using the client's TLS certificate for
authentication, Incus also supports the user derive a `bearer` token and
use it through the HTTP `Authorization` header.

To do this, the user must generate a signed `JWT` which has its
`Subject` field set to the full fingerprint of their client certificate,
it must have valid `NotBefore` and `NotAfter` fields and be signed by
the client certificate's private key.

Such a token can be generated from the current client certificate with
[`incus remote get-client-token`](incus_remote_get-client-token.md).

Browser based clients which cannot set HTTP headers on WebSocket
connections can instead send the token once through a `POST` request to
`/tls/login` with the token in the `Authorization` header. On success,
Incus stores the token in a `Secure`, `HttpOnly` cookie named `tls_jwt`
which is then accepted for all subsequent requests until the token
expires. A request to `/tls/logout` clears the cookie.

(authentication-add-certs)=
#### Adding trusted certificates to the server

The preferred way to add trusted clients is to directly add their certificates to the trust store on the server.
To do so, copy the client certificate to the server and register it using [`incus config trust add-certificate <file>`](incus_config_trust_add-certificate.md).

(authentication-ca-certs)=
#### Trusting a certificate authority

Instead of adding every client certificate, you can add a CA certificate to the trust store.
Any client certificate issued by that CA is then trusted as if the CA entry itself had been presented: the client is identified by the fingerprint of the CA entry and inherits its type, restrictions and projects.
The client must present any intermediate certificate between its own certificate and the trusted CA, and its certificate must allow the `clientAuth` extended key usage if it specifies any.
At most five intermediate certificates are accepted and only the first one presented for a given subject is considered.

This makes it possible to use short-lived client certificates issued by an internal PKI without updating the trust store on every renewal.
Revocation lists aren't consulted for such certificates, so remove the CA entry from the trust store to revoke all the certificates it issued.
Certificates that are directly present in the trust store always take precedence over a matching CA entry.
If a client certificate leads to more than one CA entry (for example, an issuing CA and the root CA above it), the entry closest to the client certificate applies.
For that reason, a restricted client can't replace or remove its own trust store entry when a trusted CA may have issued its certificate, as that certificate would then be trusted through the CA entry.

(authentication-token)=
#### Adding client certificates using tokens

You can also add new clients by using tokens. Tokens expire after a configurable time ({config:option}`server-core:core.remote_token_expiry`) or once they've been used.

To use this method, generate a token for each client by calling [`incus config trust add`](incus_config_trust_add.md), which will prompt for the client name.
The clients can then add their certificates to the server's trust store by providing the generated token when prompted.

<!-- Include start NAT authentication -->

```{note}
If your Incus server is behind NAT, you must specify its external public address when adding it as a remote for a client:

    incus remote add <name> <IP_address>

When generating the token on the server, Incus includes a list of IP addresses that the client can use to access the server.
However, if the server is behind NAT, these addresses might be local addresses that the client cannot connect to.
In this case, you must specify the external address manually.
```

<!-- Include end NAT authentication -->

Alternatively, the clients can provide the token directly when adding the remote: [`incus remote add <name> <token>`](incus_remote_add.md).

### Using a PKI system

In a {abbr}`PKI (Public key infrastructure)` setup, a system administrator manages a central PKI that issues client certificates for all the Incus clients and server certificates for all the Incus daemons.

To enable PKI mode, complete the following steps:

1. Add the {abbr}`CA (Certificate authority)` certificate to all machines:

   - Place the `client.ca` file in the clients' configuration directories (`~/.config/incus`).
   - Place the `server.ca` file in the server's configuration directory (`/var/lib/incus`).
1. Place the certificates issued by the CA on the clients and the server, replacing the automatically generated ones.
1. Restart the server.

In that mode, any connection to an Incus daemon will be done using the
pre-seeded CA certificate.

If the server certificate isn't signed by the CA, the connection will simply go through the normal authentication mechanism.
If the server certificate is valid and signed by the CA, then the connection continues without prompting the user for the certificate.

Note that the generated certificates are not automatically trusted. You must still add them to the server in one of the ways described in {ref}`authentication-trusted-clients`.
In that mode, only client certificates issued by the CA can be added to the trust store.

Alternatively, you can set {config:option}`server-core:core.trust_ca_certificates` to `true` to have the server automatically trust any valid client certificate issued by the CA.
Such certificates don't need to be added to the trust store and get full access to the server, unless they are added to the trust store as restricted certificates.
Certificates listed in a `ca.crl` file placed in the server's configuration directory are rejected.
If that revocation list is outside of its validity period, all certificates relying on the CA are rejected until it is replaced.

```{caution}
Only enable `core.trust_ca_certificates` with a CA dedicated to Incus, as anyone holding a certificate issued by that CA can then administer the server.
```

(authentication-encrypted-keys)=
### Encrypting local keys

To generate a new client certificate with an encrypted private key, use:

```sh
incus remote generate-certificate --encrypt
```

Generation fails if the certificate or private key file already exists.
This restriction prevents accidentally replacing credentials that a server may already trust.
The `--encrypt` option encrypts newly generated keys only.

The command prompts for a passphrase and confirmation.
The private key is encrypted before it is written to disk.
Use `--tls-cert <certificate-path>` and `--tls-key <key-path>` together to choose {ref}`output files for the client certificate and key <remote-client-certificate>`.

To encrypt an existing client key while preserving the client identity, use:

```
ssh-keygen -p -o -f .config/incus/client.key
```

```{note}
Unless you enable [`keepalive` mode](remote-keepalive), then every single call to Incus will cause the prompt which may get a bit annoying:

    $ incus list remote-host:
    Password for client.key:
    ┌──────┬───────┬──────┬──────┬──────┬───────────┐
    │ NAME │ STATE │ IPV4 │ IPV6 │ TYPE │ SNAPSHOTS │
    └──────┴───────┴──────┴──────┴──────┴───────────┘
```

To avoid the prompt, set `key_helper` in the `defaults` section of the {ref}`client configuration <client-config>` to a command that prints the password, for example one querying a password manager:

```yaml
defaults:
  key_helper: secret-tool lookup incus client
```

The helper is also used when no terminal is available.

The path of the key is passed to the helper through the `INCUS_KEY_PATH` environment variable and the name of the remote through `INCUS_KEY_REMOTE`.
This allows for a single helper to handle {ref}`remote-specific keys <remote-client-certificate>` using different passwords.

```{note}
While the `incus` command line supports encrypted keys, tools such as [Ansible's connection plugin](https://docs.ansible.com/ansible/latest/collections/community/general/incus_connection.html) do not.
```

(authentication-ssh-agent)=
### Using a key held by the SSH agent

Rather than a key file, a remote can use a key held by the SSH agent, including one stored on a hardware token such as a smart card.
The private key then never reaches the Incus client and any PIN or touch confirmation is handled by the agent.

The agent is located through the `SSH_AUTH_SOCK` environment variable and must be running whenever the remote is used.

To get the client certificate for the agent key, use:

```sh
incus remote get-client-certificate --agent
```

The certificate is generated on first use, signed by the agent key and stored as `agent.crt` in the client configuration directory.
It can then be added to the trust store of the servers, see {ref}`authentication-add-certs`.

If the agent holds more than one usable key, select it with `--agent-key`, passing either its SHA256 fingerprint or its comment as shown by `ssh-add -l`.

To add a remote authenticating with the agent key, use:

```sh
incus remote add <remote> <address> --agent
```

A trust token can be used in the same way as with a regular client certificate.

All remotes added with `--agent` share the same certificate.
To use another key or certificate for a specific remote, place the certificate matching that key in `clientcerts/<remote>.crt` in the client configuration directory.

Only Ed25519 and ECDSA keys are supported.
RSA keys can't be used as the agent can't produce the signatures required by TLS 1.3, and neither can FIDO security keys (`sk-ssh-ed25519@openssh.com` and `sk-ecdsa-sha2-nistp256@openssh.com`) as their signatures aren't valid for TLS.

```{note}
`incus remote get-client-token` and `incus remote get-client-certificate --format pfx` need direct access to the private key and so can't be used with agent keys.
```

(authentication-openid)=
## OpenID Connect authentication

Incus supports using [OpenID Connect](https://openid.net/connect/) to authenticate users through an {abbr}`OIDC (OpenID Connect)` Identity Provider.

```{note}
Authentication through OpenID Connect is supported, but there is no user role handling in place so far.
Any user that authenticates through the configured OIDC Identity Provider gets full access to Incus.
```

To configure Incus to use OIDC authentication, set the [`oidc.*`](server-options-oidc) server configuration options.
Your OIDC provider must be configured to enable the [Device Authorization Grant](https://oauth.net/2/device-flow/) type.

To add a remote pointing to an Incus server configured with OIDC authentication, run [`incus remote add <remote_name> <remote_address>`](incus_remote_add.md).
You are then prompted to authenticate through your web browser, where you must confirm the device code that Incus uses.
The Incus client then retrieves and stores the access and refresh tokens and provides those to Incus for all interactions.

Incus verifies JWT access tokens offline using the provider's signing keys.
Providers that issue opaque access tokens are also supported, in which case Incus verifies the ID token instead and checks that it was issued for the configured client ID.
The client ID used by Incus must therefore not be shared with any other application registered with the provider.
Setting `oidc.audience` disables this fallback as the audience can't be verified on an opaque access token.

Incus supports a custom OIDC claim of `incus.allowed_subnets` (list of strings), if the claim is set,
the user will only be allowed if connecting from an IP address that's part of one of the CIDR subnets listed in the claim.

```{important}
Any user that authenticates through the configured OIDC Identity Provider gets full access to Incus.
To restrict user access, you must also configure {ref}`authorization`.
Currently, the only authorization method that is compatible with OIDC is {ref}`authorization-openfga`.
```

(authentication-server-certificate)=
## TLS server certificate

Incus supports issuing server certificates using {abbr}`ACME (Automatic Certificate Management Environment)` services, for example, [Let's Encrypt](https://letsencrypt.org/).

To enable this feature, set the [relevant server configuration options](server-options-acme).

Incus supports both `HTTP-01` and `DNS-01` challenges. The set of configuration option varies between the two.

For `DNS-01`, the relevant {config:option}`server-acme:acme.provider` and {config:option}`server-acme:acme.provider.environment`
values can be found directly in the [documentation of `lego`](https://go-acme.github.io/lego/dns/index.html),
the ACME client that Incus uses behind the scenes.

For `HTTP-01`, Incus will cause `lego` to temporarily listen on port `80` so the HTTP challenge can go through.
In a cluster, the challenge runs on the leader while the other members temporarily listen on that same port and forward the challenge requests to the leader.
This allows for a certificate covering the names of all cluster members.
If your Incus server sits behind a reverse proxy, you'll need that reverse proxy to redirect HTTP traffic to HTTPS.

For ACME services that require External Account Binding (EAB), set both
{config:option}`server-acme:acme.eab.kid` and {config:option}`server-acme:acme.eab.hmac`
to the values provided by your ACME service.

## Failure scenarios

In the following scenarios, authentication is expected to fail.

### Server certificate changed

The server certificate might change in the following cases:

- The server was fully reinstalled and therefore got a new certificate.
- The connection is being intercepted ({abbr}`MITM (Machine in the middle)`).

In such cases, the client will refuse to connect to the server because the certificate fingerprint does not match the fingerprint in the configuration for this remote.

It is then up to the user to contact the server administrator to check if the certificate did in fact change.
If it did, the certificate can be replaced by the new one, or the remote can be removed altogether and re-added.

### Server trust relationship revoked

The server trust relationship is revoked for a client if another trusted client or the local server administrator removes the trust entry for the client on the server.

In this case, the server still uses the same certificate, but all API calls return a 403 code with an error indicating that the client isn't trusted.
