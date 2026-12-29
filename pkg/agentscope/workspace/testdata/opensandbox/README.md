# OpenSandbox workspace conformance case

[case.json](case.json) describes foreground commands and a binary file round trip in an attached workspace. [responses.json](responses.json) contains normalized execd responses and the capture revisions. Use the two files from the same commit.

## Replay

Select a sequence before the run. Go uses `direct`. Python uses `with_parent` because its upload calls `mkdir -p /tmp` internally. An entry with `via: "upload"` is that observed request, so the driver calls the upload once and lets the client issue the command.

Run each entry in `cases` in a fresh session. Consume operation IDs in sequence, once each. Match a foreground script directly or as the script argument to `sh -c`, with the specified `cwd`. Endpoint discovery, health checks and HTTP body framing may vary. Serve the recorded commands over loopback without executing them.

## Assertions

- **Commands.** For `exact_per_stream`, concatenate text in arrival order within each stream. Compare stdout and stderr separately as exact UTF-8, preserving whitespace. Either stream can arrive first. Replay both `exec7` variants. Require one final event with the exact exit code, including 7 from `CommandExecError`.
- **Files.** Decode `bytes_base64` before hashing. Require a JSON metadata file part with the specified path and mode, and a file part containing the input bytes. Compare SHA-256 hex digests of the upload and each download independently. Serve `witness_base64` for the witness and the uploaded bytes for the binary download.
- **Truncation.** For `drop_terminal`, replay up to the selected command, omit its final event and finish the response normally. Require `missing_terminal` from that call. A timeout or inferred exit fails. Skip remaining work and proceed to deletion.
- **Cleanup.** Require one successful delete in every case, including truncation.

## Capture

The [reference runs](https://github.com/lilong555/fast-sandbox/actions/runs/52468951519/job/162315720698) used OpenSandbox with execd 1.3.1 on Docker. Both commands appended to the witness file, which read back as `AB`. The second command emitted stdout first in one run and stderr first in the other. The streams retain the event order, output and terminal fields with fixed IDs and timestamps. The truncation cases are derived from these responses. Replay checks client behavior. The reference runs check actual writes and sandbox cleanup.
