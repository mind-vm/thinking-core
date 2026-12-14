# thinking-core bench: https://api.eu.edenai.run/v3/

Seed 1 · 24 runs. Tokens are as reported by the endpoint's usage fields. Medians over all runs, failed ones included.

## vertex/deepseek-ai/deepseek-v4.1-flash-maas@eu

| agent | correct | accuracy | median prompt tok | median completion tok | median turns | median tool calls | median wall s | errors |
|---|---:|---:|---:|---:|---:|---:|---:|---:|
| thinking-core | 24/24 | 100% | 3660 | 366 | 2.5 | 8 | 6.4 | 0 |

### Per task

| task | agent | correct | median prompt tok | median turns |
|---|---|---:|---:|---:|
| lookup | thinking-core | 3/3 | 2083 | 2 |
| overdue_de | thinking-core | 3/3 | 3948 | 3 |
| pro_signups_2025 | thinking-core | 3/3 | 2200 | 2 |
| manager_march | thinking-core | 3/3 | 3372 | 2 |
| top_enterprise_h1 | thinking-core | 3/3 | 8220 | 5 |
| top_feature_march | thinking-core | 3/3 | 2118 | 2 |
| free_api_q2 | thinking-core | 3/3 | 5877 | 4 |
| overdue_enterprise_usage | thinking-core | 3/3 | 5918 | 4 |

