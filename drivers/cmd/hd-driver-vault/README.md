Vault driver
------------

The driver enables Honeydipper to lookup secrets from a Hashcorp Vault secret
store. Hashcorp libraries used in this driver are released under MPLv2 license,
and the source code is available at
https://github.com/hashicorp/vault/tree/main/api.

## Configuration

The driver is configured through the `drivers.hd-driver-vault.data` options and,
for every key that is not set there, through an environment variable.

Option lookup is **not** a fallback chain. `serverName` selects one location and
only that location is read:

* with a server name the key is read from `data.<server>.<key>`;
* without one it is read from `data.<key>`.

`dipper.GetMapData` is a plain path walk over the staged configuration, so
`data.<key>` is never consulted when a server name is given. Operators using named
servers (paths like `vault1:secret/data/app`) therefore have to configure
`data.vault1.*`; a bare `data.k8sTokenPath` only covers the unnamed server. The
environment variable is used whenever the selected option is missing or empty.

| key                  | env var                | description                                              |
| -------------------- | ---------------------- | -------------------------------------------------------- |
| `addr`               | `VAULT_ADDR`           | vault server address                                     |
| `token`              | `VAULT_TOKEN`          | static token used when neither auth method below is set  |
| `k8sRole`            | `VAULT_K8S_ROLE`       | role for the kubernetes auth login                       |
| `k8sTokenPath`       | `VAULT_K8S_TOKEN_PATH` | path of the JWT file for the kubernetes auth login       |
| `k8sTokenEnv`        | `VAULT_K8S_TOKEN_ENV`  | name of the env var that holds the JWT itself            |
| `approle.role_id`    | `VAULT_ROLE_ID`        | approle role id                                          |
| `approle.secret_id`  | `VAULT_SECRET_ID`      | approle secret id                                        |

The dispatch order is `k8sRole`, then approle, then the static token.

## Kubernetes auth service account token

`k8sTokenPath` and `k8sTokenEnv` tell the kubernetes auth login where the service
account JWT is. They exist because the hashicorp library reads a fixed default, and a
pod that also has to talk to the apiserver must leave that default alone: the
serviceaccount admission plugin injects an apiserver audience token there. The vault
audience token therefore lives on a separate mount (or in an environment variable)
that these knobs point at.

Set at most one of them. The precedence is explicit:

1. `k8sTokenPath`, a file path handed to the library as
   `auth.WithServiceAccountTokenPath`;
2. `k8sTokenEnv`, the *name* of an environment variable holding the token, handed to
   the library as `auth.WithServiceAccountTokenEnv`;
3. nothing configured: no login option is passed at all, so the library resolves its
   own default, whatever that is in the version this driver is built against. For
   `vault/api/auth/kubernetes` v0.8.0 it is the projected token at
   `/var/run/secrets/kubernetes.io/serviceaccount/token`, but the driver does not
   keep a copy of it and does not need updating if upstream moves it.

The driver never reads the token itself. Both knobs are translated into the
library's own login options, so the reading, and any upstream change to how it is
read, stays in upstream code. The one thing the driver does check is a configured
file: it `stat`s it, and requires an existing regular file with something in it. That
is because `WithServiceAccountTokenPath` accepts a 0 byte file without an error, and
the library then silently reads its own default instead, which in a pod that needs
the apiserver is a different audience. A missing, empty or non regular token file
therefore fails with an error naming the configured path instead of presenting the
wrong token to vault.

When both knobs are configured `k8sTokenPath` wins and a warning naming both is
logged once per server.

The library reads the token on every RPC because the client is built per RPC rather
than cached, so a rotated projected token is picked up without a restart. Failures of
the kubernetes auth setup or login are reported as errors naming the vault server, the
role and the configured token source (never the token itself), and are turned into an
error reply by the rpc router. The approle and static token paths are unchanged and
still report failures the way they always did.
