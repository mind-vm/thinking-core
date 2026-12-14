# thinking-core bench: https://api.eu.edenai.run/v3/

Seed 1 · 24 runs. Tokens are as reported by the endpoint's usage fields. Medians over all runs, failed ones included.

## mistral/devstral-small-latest@eu

| agent | correct | accuracy | median prompt tok | median completion tok | median turns | median tool calls | median wall s | errors |
|---|---:|---:|---:|---:|---:|---:|---:|---:|
| thinking-core | 24/24 | 100% | 2562 | 347 | 2 | 10 | 3.0 | 0 |

### Per task

| task | agent | correct | median prompt tok | median turns |
|---|---|---:|---:|---:|
| lookup | thinking-core | 3/3 | 993 | 1 |
| overdue_de | thinking-core | 3/3 | 2350 | 2 |
| pro_signups_2025 | thinking-core | 3/3 | 985 | 1 |
| top_enterprise_h1 | thinking-core | 3/3 | 3958 | 3 |
| manager_march | thinking-core | 3/3 | 2643 | 2 |
| top_feature_march | thinking-core | 3/3 | 1000 | 1 |
| free_api_q2 | thinking-core | 3/3 | 2574 | 2 |
| overdue_enterprise_usage | thinking-core | 3/3 | 3302 | 2 |

