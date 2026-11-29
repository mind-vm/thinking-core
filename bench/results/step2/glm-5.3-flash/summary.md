# thinking-core bench: https://api.eu.edenai.run/v3/

Seed 1 · 120 runs. Tokens are as reported by the endpoint's usage fields. Medians over all runs, failed ones included.

## mistral/zai-glm-5-3-flash@eu

| agent | correct | accuracy | median prompt tok | median completion tok | median turns | median tool calls | median wall s | errors |
|---|---:|---:|---:|---:|---:|---:|---:|---:|
| thinking-core | 23/24 | 96% | 2537 | 584 | 2 | 5 | 4.5 | 0 |
| tool-calling | 17/24 | 71% | 35266 | 7547 | 3 | 6 | 44.8 | 1 |
| script | 23/24 | 96% | 2665 | 694 | 2 | 6 | 6.3 | 0 |
| state | 24/24 | 100% | 922 | 539 | 1 | 6 | 3.2 | 0 |
| data | 24/24 | 100% | 2287 | 599 | 2 | 6 | 4.0 | 0 |

### Per task

| task | agent | correct | median prompt tok | median turns |
|---|---|---:|---:|---:|
| lookup | thinking-core | 3/3 | 1974 | 2 |
| lookup | tool-calling | 3/3 | 1520 | 2 |
| lookup | script | 3/3 | 1772 | 2 |
| lookup | state | 3/3 | 872 | 1 |
| lookup | data | 3/3 | 1835 | 2 |
| overdue_de | thinking-core | 3/3 | 2698 | 2 |
| overdue_de | tool-calling | 2/3 | 22213 | 3 |
| overdue_de | script | 2/3 | 2216 | 2 |
| overdue_de | state | 3/3 | 3815 | 3 |
| overdue_de | data | 3/3 | 2222 | 2 |
| pro_signups_2025 | thinking-core | 2/3 | 3202 | 3 |
| pro_signups_2025 | tool-calling | 3/3 | 9654 | 3 |
| pro_signups_2025 | script | 3/3 | 4397 | 3 |
| pro_signups_2025 | state | 3/3 | 862 | 1 |
| pro_signups_2025 | data | 3/3 | 5985 | 3 |
| top_enterprise_h1 | thinking-core | 3/3 | 2595 | 2 |
| top_enterprise_h1 | tool-calling | 3/3 | 95657 | 4 |
| top_enterprise_h1 | script | 3/3 | 2754 | 2 |
| top_enterprise_h1 | state | 3/3 | 2516 | 2 |
| top_enterprise_h1 | data | 3/3 | 9008 | 3 |
| manager_march | thinking-core | 3/3 | 2526 | 2 |
| manager_march | tool-calling | 1/3 | 35260 | 3 |
| manager_march | script | 3/3 | 6721 | 4 |
| manager_march | state | 3/3 | 901 | 1 |
| manager_march | data | 3/3 | 2302 | 2 |
| top_feature_march | thinking-core | 3/3 | 2078 | 2 |
| top_feature_march | tool-calling | 2/3 | 36217 | 2 |
| top_feature_march | script | 3/3 | 3434 | 3 |
| top_feature_march | state | 3/3 | 877 | 1 |
| top_feature_march | data | 3/3 | 2020 | 2 |
| free_api_q2 | thinking-core | 3/3 | 2493 | 2 |
| free_api_q2 | tool-calling | 0/3 | 51957 | 3 |
| free_api_q2 | script | 3/3 | 2257 | 2 |
| free_api_q2 | state | 3/3 | 2218 | 2 |
| free_api_q2 | data | 3/3 | 2635 | 2 |
| overdue_enterprise_usage | thinking-core | 3/3 | 3372 | 2 |
| overdue_enterprise_usage | tool-calling | 3/3 | 42754 | 4 |
| overdue_enterprise_usage | script | 3/3 | 3011 | 2 |
| overdue_enterprise_usage | state | 3/3 | 929 | 1 |
| overdue_enterprise_usage | data | 3/3 | 935 | 1 |

