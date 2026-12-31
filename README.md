# drive-translate

API to WebDAV. Describe your HTTP file API in a JSON file and it mounts as a
drive on Windows, macOS and Linux; files stay on the server, only a size-limited
cache is kept on your machine.

    Explorer / Finder  ->  rclone  ->  drive-translate (127.0.0.1)  ->  your API

## Needs

- [rclone](https://rclone.org/downloads/)
- Windows: [WinFsp](https://winfsp.dev/)
- Linux: FUSE 3
- macOS: nothing else, it mounts with the built-in NFS client (`rclone nfsmount`)

## Use

    go install github.com/realairr/drive-translate@latest

Copy one of the [examples](examples) to `config.json` in your user config folder
(`%APPDATA%\drive-translate` on Windows, `~/.config/drive-translate` on Linux,
`~/Library/Application Support/drive-translate` on macOS) and put your address
and key in it. The file holds the key, so keep it private.

    drive-translate mount               # uses "mount" from the config
    drive-translate mount ~/Drive       # or a drive letter, or an existing folder
    drive-translate autostart           # mount at every sign-in
    drive-translate autostart off       # stop doing that
    drive-translate serve               # only the WebDAV server, for other clients

Ctrl+C unmounts. In the background it logs to `drive.log` next to the config. It
uses a registry Run entry on Windows, a systemd user unit on Linux and a launch
agent on macOS.

Flags go before the command: `-config file.json`, `-addr`, `-rclone`.

## Config

| Key | Meaning |
|---|---|
| `url` | base address of the API, `https` only (or localhost) |
| `headers` | sent with every request, usually `Authorization` |
| `mount` | drive letter or folder |
| `cache` | size limit of the local cache, default `5G` |
| `roots` | optional fixed folders, `{"name": "parent ID"}`; `a/b` nests them, and a folder listed here shows only here |
| `list` | required. `request`, `items` (path to the array), `fields` (`id`, `name`, `parent`, `size`, `modified`, `dir`), `skip`, `link`, `quota` |
| `download` | required. `request`; byte ranges are used when the server has them |
| `upload` | `mode`: `raw` (the body is the file), `multipart` (`field`, `body`) or `chunks` (`id`, `part`, `cancel`, `chunk`, `parallel`) |
| `mkdir`, `move`, `delete` | `request` and an optional JSON `body` |
| `copy` | without it the file is downloaded and uploaded again |
| `overwrite` | `delete-old` if an upload adds a second file instead of replacing |

A request is `"METHOD path?query"` below `url`. Placeholders: `{id}`, `{name}`,
`{parent}`, `{size}`, `{replaces}` (ID of the file being overwritten), and for
chunks `{upload}`, `{offset}`, `{sha256}` (of the whole file, on the last piece).
A query parameter or body field that comes out empty is left out. Conditions
(`dir`, `skip`, `link`) are `field=value`, `field!=value` or a field that is true.
`modified` is Unix seconds or RFC 3339. A listing without `{parent}` in its
request must return the whole tree with a `parent` field.

An operation you leave out is one the drive cannot do: without `upload` it is
read-only. Not covered: request signing (S3) and OAuth token refresh.

## Good to know

- Saving over a file sends `{replaces}`, so a server can keep its link and put
  the old version in its trash.
- A file that matches `link` is hidden at once but deleted only 15 seconds
  later: programs that save through a temporary file delete the original first,
  and this way the new version keeps the link. Renaming the original away as a
  backup still takes the link with it.
- Uploads need a `Content-Length`, so a broken transfer never replaces a file
  with half of it.
- Symbolic links, permissions and modification times are not stored.
- macOS has been built and unit tested only, not yet mounted on real hardware.
- On macOS the drive goes through a local NFS server in rclone that has no
  password. While it is mounted, other programs and users of the same Mac can
  reach your files. Do not mount it on a shared Mac.

## License

MIT
