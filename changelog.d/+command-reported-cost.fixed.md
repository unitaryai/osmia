**A command-engine run's reported cost now reaches its result.** When a
command's result line carries `total_cost_usd`, Osmia records it as the run's
cost unless a larger cost arrived as cost events, so the ticket's completion
comment shows it. A result from any engine with no
token counts no longer reports "0 in / 0 out" tokens.
