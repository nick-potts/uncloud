# uc caddy cert ls

List certificates in local Caddy storage.

## Synopsis

List local certificates and copies received from other Caddy machines.
The list can include older certificates. Custom storage locations are excluded.
This does not check whether Caddy serves or trusts a certificate.

```
uc caddy cert ls [flags]
```

## Options

```
  -h, --help             help for ls
  -m, --machine string   Name or ID of the machine to read certificate storage from. (default is connected machine)
  -o, --output string    Output format: 'json' or empty for a human-readable table.
```

## Options inherited from parent commands

```
      --connect string          Connect to a remote cluster machine without using the Uncloud configuration file. [$UNCLOUD_CONNECT]
                                Format: [ssh://]user@host[:port], ssh+go://user@host[:port], tcp://host:port, or unix:///path/to/uncloud.sock
  -c, --context string          Name of the cluster context to use (default is the current context). [$UNCLOUD_CONTEXT]
      --uncloud-config string   Path to the Uncloud configuration file. [$UNCLOUD_CONFIG] (default "~/.config/uncloud/config.yaml")
```

## See also

* [uc caddy cert](uc_caddy_cert.md)	 - Inspect certificates in local Caddy storage.

