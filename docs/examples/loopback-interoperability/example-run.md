# Loopback example run

Captured December 6, 2026, on Windows using `127.0.0.1`.
All three pairings passed a 1 MiB binary upload and download with matching file contents.

The captures below contain only test traffic

| Capture | FTP control port |
| --- | ---: |
| [curl client / Go server](curl-client-go-server.pcapng) | 58346 |
| [Go client / pyftpdlib server](go-client-external-server.pcapng) | 62918 |
| [Go client / Go server](go-client-go-server.pcapng) | 65002 |

Open a capture in Wireshark
TCP streams 0 and 2 contain upload/download commands; streams 1 and 3 contain file data.
