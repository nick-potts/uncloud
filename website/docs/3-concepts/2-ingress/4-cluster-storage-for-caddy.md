# Sharing Caddy certificates

With `uc caddy deploy`, you choose which machines can receive HTTPS private keys. By default that includes
every machine running the managed Caddy service. To limit access, select the machines that handle public traffic.

```shell
uc caddy deploy --machine east,west
```

The operator signs this list as part of Waypost membership. Starting a container called `caddy` cannot grant
access. Removing a machine stops new transfers once its peers learn of the change. It cannot erase keys the
machine already received.

When moving to a new set of machines, add the new ingresses first. Check that they have the certificates
before removing the last old ingress. Without a local or reachable copy, Caddy has to place a fresh order.

## Who renews a certificate?

Each machine ranks the selected machines by hashing the hostname with each stable machine ID. The first
machine normally gets the certificate. Different sites can have different issuers. A rename, a missed heartbeat
or adding a worker outside the placement leaves the ranking alone.

- **If you remove the issuer**, the next machine moves up. It keeps serving its copy and starts renewal if
  the certificate is already due.
- **If the issuer just goes offline**, the ranking stays the same. For a 90-day certificate, the first three
  machines can start renewal with about 30, 15 and 10 days left. Caddy can also follow the CA's renewal guidance.
- **If the site is new**, the first machine starts immediately. The next waits five minutes for a copy.
  All backups can try within ten minutes. A machine without a certificate can forward validation requests
  while it waits, but it can't serve HTTPS for that hostname yet.

A network split can cause duplicate orders. When the machines reconnect, they prefer the valid certificate
that expires last and use a hash of the public chain to break ties. Keep DNS and port 80 pointed at working
ingresses so the CA can validate the domain. A peer can forward an HTTP-01 challenge to the issuer.

Uncloud checks for renewals every 30 seconds. Allow about a minute for a replacement to reach the other
ingresses. Caddy keeps the old certificate loaded while it orders a replacement. As with other configuration
reloads, a connection arriving during the switch may need a retry.

## What gets shared?

Waypost announcements contain a hostname, expiry and public chain fingerprint. Caddy machines fetch the
certificate chain and matching private key over an authenticated, direct stream. They check the name, key,
validity and trust chain before saving the pair together. Each machine can restart with its local copy.
ACME accounts stay local.

Sharing covers exact public DNS names from published HTTPS ports. Each host must trust the issuing CA.
If you install a private root, restart `uncloudd` so it picks up the new trust store.
Caddy handles custom sites, wildcard certificates, IP addresses and internal names separately. A custom
`storage` option or a Compose-managed Caddy service leaves certificate storage to you.

Uncloud keeps older peer copies on disk so a saved Caddyfile still works after a failed reload.
The data directory and its backups contain private keys. Restrict access to both.
Use `uc caddy cert ls --machine east` to see the local inventory, including older copies. Use
`uc caddy config --machine east` to check the generated routes and any load errors.

## Upgrading from earlier versions

This branch requires fresh hosts. If you use `storage uncloud`, export the old store **before** retiring
the old cluster. The archive includes private keys and account credentials. Keep it private.

1. With the old CLI connected to the old cluster, find a running Caddy container with `uc inspect caddy`.
   Replace `CONTAINER_ID` below with its ID. One export covers the old shared store.

   ```shell
   umask 077
   uc exec -T --container CONTAINER_ID caddy caddy storage export --config /etc/caddy/Caddyfile --output - > caddy.tar
   tar -tf caddy.tar > /dev/null
   ```

2. With the new CLI, initialise the new cluster with one Caddy machine. Before publishing any sites,
   import the trusted archive into that machine's empty store.

   ```shell
   uc exec -T caddy caddy storage import --config /etc/caddy/Caddyfile --input - < caddy.tar
   uc caddy cert ls
   ```

3. Check the names and expiry dates. Publish the sites on that machine first, then add the other ingresses.
   Check the certificate served by each new address before switching traffic. Keep the old installation
   available until you've verified the cutover.
