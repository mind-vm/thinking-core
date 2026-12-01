1200 runs, 0 of them infrastructure errors (left out below).

### Pass rate by arm and model

| arm | deepseek-v4.1-flash | glm-5.3-flash | qwen3.6-35b-a3b | gpt-oss-20b | devstral-small | gemini-3.5-flash-lite | all models (95% CI) |
|---|---:|---:|---:|---:|---:|---:|---:|
| C-state | 99% (99/100) | 99% (99/100) | 90% (90/100) | 93% (93/100) | 100% (100/100) | 90% (90/100) | **95% (571/600)** (93–97) |
| L-loop | 99% (99/100) | 100% (100/100) | 92% (92/100) | 95% (95/100) | 99% (99/100) | 91% (91/100) | **96% (576/600)** (94–97) |

### Pass rate by task and arm (all models)

| task | probes | C-state | L-loop |
|---|---|---:|---:|
| 01-lookup | one call, then finish | 100% (60/60) | 100% (60/60) |
| 02-chain | a call that needs the previous call's result | 100% (60/60) | 100% (60/60) |
| 03-sum | computing over a list instead of guessing | 90% (54/60) | 88% (53/60) |
| 04-carry | data kept across turns, read once | 67% (40/60) | 75% (45/60) |
| 05-recover | a failing call retried, the run goes on | 98% (59/60) | 100% (60/60) |
| 06-args | an object argument with an enum and an array | 100% (60/60) | 98% (59/60) |
| 07-followup | a second question in the same session | 98% (59/60) | 100% (60/60) |
| 08-notool | answering without touching the API | 100% (60/60) | 100% (60/60) |
| 09-select | the right one of 20 functions | 98% (59/60) | 100% (60/60) |
| 10-once | an effect done exactly once, then stop | 100% (60/60) | 98% (59/60) |

### Paired against C-state (same model, task and repetition)

Discordant pairs only: *C only* is pairs C passed and the other arm failed. p is McNemar's exact two-sided test.

| arm | pairs | C only | arm only | p |
|---|---:|---:|---:|---:|
| L-loop | 600 | 8 | 13 | 0.383 |

### Why runs failed

| failure | C-state | L-loop |
|---|---:|---:|
| duplicate_effect | 0 | 2 |
| lost_data | 3 | 8 |
| no_answer | 1 | 0 |
| turn_cap | 0 | 6 |
| wrong_answer | 25 | 8 |
| *infrastructure* | 0 | 0 |

### Cost and effort per run (means)

| arm | turns | first reply valid (without 05) | script/tool errors | prompt tok | completion tok | $ per run | $ per pass |
|---|---:|---:|---:|---:|---:|---:|---:|
| C-state | 1.5 | 100% (538/540) | 0.12 | 957 | 189 | 0.00033 | 0.00034 |
| L-loop | 2.2 | 99% (537/540) | 0.16 | 1599 | 244 | 0.00051 | 0.00053 |
