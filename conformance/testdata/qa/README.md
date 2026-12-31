# QA normalizer test data

Hand-written k6 `--summary-export` documents in the structure k6 documents, and budgets files, for
`conformance/cmd/qa-normalize/`. The k6 field names are unmeasured until the first pinned k6 run.

| file | used with | expected outcome |
|---|---|---|
| `k6-ok.json` | `--open-model`, default budgets | exit 0, verdict pass |
| `k6-ok.json` | `--open-model --fault <text>` | exit 0, `fault.pass` true |
| `k6-slow.json` | `--open-model`, default budgets | exit 1, `latency_p99_ms` BREACH (p99 1800 > 500) |
| `k6-failing.json` | `--open-model`, default budgets | exit 1, `error_rate` BREACH (0.2 > 0.01) |
| `k6-failing.json` | `--open-model --fault <text>` | exit 1, `fault.pass` false |
| `k6-ok.json` | closed model, default budgets | exit 2, REFUSED, no file written |
| `k6-failing.json` + `budgets-no-latency.yaml` | closed model | exit 1, judged on error rate only |
| `k6-ok.json` + `budgets-no-latency.yaml` | closed model | exit 0, judged on error rate only |
| `k6-missing-p99.json` | `--open-model` | exit 2, names `http_req_duration` and `p(99)` |
| `k6-trailing.json` | `--open-model` | exit 2, data follows the JSON value |
| `budgets-unknown-key.yaml` | any | exit 2, names `qa.budget.latency_p77_ms` |
| `budgets-negative.yaml` | any | exit 2, names `qa.budget.error_rate` |
| `budgets-malformed.yaml` | any | exit 2, YAML error |
| `pprof-top-cpu-ok.txt` | `--open-model` and the three process flags | exit 0, one `processes` entry, `cpu_seconds` 0.09 |
| `pprof-top-unit-ns.txt` | reader | 2000000ns = 0.002 seconds |
| `pprof-top-unit-us.txt` | reader | 500us = 0.0005 seconds |
| `pprof-top-unit-ms.txt` | reader | 100ms = 0.1 seconds |
| `pprof-top-unit-s.txt` | reader | 1.55s = 1.55 seconds |
| `pprof-top-unit-hrs.txt` | reader | 2hrs = 7200 seconds |
| `pprof-top-no-total.txt` | the three process flags | exit 2, names the file and the missing `Total samples` line |
| `pprof-top-two-totals.txt` | the three process flags | exit 2, names the file and two `Total samples` lines |
| `pprof-top-unknown-unit.txt` | the three process flags | exit 2, names the file and the unknown unit |
| `pprof-top-not-cpu.txt` | the three process flags | exit 2, names the file and that the sample type is not CPU time |
| `pprof-top-negative.txt` | the three process flags | exit 2, names the file and the negative number |
| `pprof-top-nan.txt` | the three process flags | exit 2, names the file and the non-finite number |
| `budgets-process-cpu.yaml` | `--open-model`, no profile | exit 2, names `qa.budget.process_cpu_seconds_max` |
