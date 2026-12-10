**The command engine's retry count is configurable.** Set
`engines.command.max_retries` to choose how many times Osmia relaunches a
failed live run that starts on the command engine. It defaults to `1`, as
before; `0` stops a tool's reported failure, such as a decided "nothing to
change" outcome, from being repeated. See
[Configuration](https://github.com/unitaryai/osmia/blob/main/docs/getting-started/configuration.md#command-engine).
