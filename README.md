# drive-translate

API to WebDAV. The result mounts as a drive on Windows, macOS and Linux; files
stay on the server, only a size-limited cache is kept on your machine.

    Explorer / Finder  ->  rclone  ->  drive-translate (127.0.0.1)  ->  your server

## Needs

- [rclone](https://rclone.org/downloads/)
- Windows: [WinFsp](https://winfsp.dev/)
- Linux: FUSE 3
- macOS: nothing else, it mounts with the built-in NFS client (`rclone nfsmount`)

## Use

    go install github.com/realairr/drive-translate@latest

    drive-translate mount S:              # Windows
    drive-translate mount ~/Drive       # macOS, Linux (the folder must exist)

The first run asks for the API base URL and a key and saves them in your
user config folder. `-server` and `DRIVE_KEY` override them. Ctrl+C unmounts.

To have it mounted at every sign-in, run `mount` once (it saves the key), then:

    drive-translate autostart S:          # or a folder on macOS and Linux
    drive-translate autostart off         # stop doing that

It runs in the background and logs to `drive.log` next to the key. It uses a
registry Run entry on Windows, a systemd user unit on Linux and a launch agent
on macOS.

`drive-translate serve` only starts the WebDAV server and prints its address and
password, for any other WebDAV client.

Flags go before the command: `-server`, `-cache 5G`, `-addr`.

## Good to know

- Saving over a file keeps its public link. The old version goes to the trash,
  where it counts against your space until it expires (30 days).
- Deleting also goes to the trash. A file with a link is hidden at once but
  deleted only 15 seconds later: programs that save through a temporary file
  delete the original first, and this way the new version keeps the link.
  Renaming the original away as a backup still takes the link with it.
- Uploads need a `Content-Length`, so a broken transfer never replaces a file
  with half of it.
- Symbolic links, permissions and modification times are not stored.
- macOS has been built and unit tested only, not yet mounted on real hardware.
- On macOS the drive goes through a local NFS server in rclone that has no
  password. While it is mounted, other programs and users of the same Mac can
  reach your files. Do not mount it on a shared Mac.

## The API it speaks

It works with any server that offers these under the base URL you give it, with
`Authorization: Bearer <key>`. All values are strings.

| Call | Body or query | Answer |
|---|---|---|
| `POST state` | `{}` | `user` (`login`, `quota`), `root`, `files`: `id`, `owner`, `parent`, `name`, `size`, `kind` (`file`, `folder`, `upload`), `access`, `trash`, `touched` |
| `POST folder` | `name`, `parent` | |
| `POST upload` | `name`, `parent`, `size`, optional `replaces` | `id` |
| `POST part?id=&offset=&sha=` | raw bytes, in order; early chunks wait | |
| `GET download?id=` | byte ranges | the file |
| `POST move`, `copy` | `id`, `parent`, `name` | |
| `POST delete`, `cancel` | `id` | |

## License

MIT
