# thinking-core bench: https://api.eu.edenai.run/v3/

Seed 1 · 120 runs. Tokens are as reported by the endpoint's usage fields. Medians over all runs, failed ones included.

## vertex/deepseek-ai/deepseek-v4.1-flash-maas@eu

| agent | correct | accuracy | median prompt tok | median completion tok | median turns | median tool calls | median wall s | errors |
|---|---:|---:|---:|---:|---:|---:|---:|---:|
| thinking-core | 23/24 | 96% | 2547 | 348 | 2 | 6 | 3.3 | 0 |
| tool-calling | 19/24 | 79% | 214650 | 3494 | 8 | 49 | 26.8 | 0 |
| script | 24/24 | 100% | 2353 | 494 | 2 | 9 | 4.2 | 0 |
| state | 24/24 | 100% | 2395 | 369 | 2 | 5.5 | 3.1 | 0 |
| data | 22/24 | 92% | 2639 | 336 | 2 | 10 | 3.1 | 0 |

### Per task

| task | agent | correct | median prompt tok | median turns |
|---|---|---:|---:|---:|
| lookup | thinking-core | 3/3 | 2086 | 2 |
| lookup | tool-calling | 3/3 | 1805 | 2 |
| lookup | script | 3/3 | 868 | 1 |
| lookup | state | 3/3 | 893 | 1 |
| lookup | data | 3/3 | 899 | 1 |
| overdue_de | thinking-core | 3/3 | 2372 | 2 |
| overdue_de | tool-calling | 2/3 | 202748 | 7 |
| overdue_de | script | 3/3 | 3892 | 3 |
| overdue_de | state | 3/3 | 3546 | 3 |
| overdue_de | data | 3/3 | 4590 | 3 |
| pro_signups_2025 | thinking-core | 3/3 | 2124 | 2 |
| pro_signups_2025 | tool-calling | 2/3 | 150485 | 11 |
| pro_signups_2025 | script | 3/3 | 859 | 1 |
| pro_signups_2025 | state | 3/3 | 884 | 1 |
| pro_signups_2025 | data | 3/3 | 1940 | 2 |
| top_enterprise_h1 | thinking-core | 2/3 | 4117 | 3 |
| top_enterprise_h1 | tool-calling | 3/3 | 600204 | 11 |
| top_enterprise_h1 | script | 3/3 | 5234 | 3 |
| top_enterprise_h1 | state | 3/3 | 3702 | 3 |
| top_enterprise_h1 | data | 3/3 | 4360 | 3 |
| manager_march | thinking-core | 3/3 | 2526 | 2 |
| manager_march | tool-calling | 2/3 | 294428 | 9 |
| manager_march | script | 3/3 | 3621 | 3 |
| manager_march | state | 3/3 | 2346 | 2 |
| manager_march | data | 3/3 | 2329 | 2 |
| top_feature_march | thinking-core | 3/3 | 2225 | 2 |
| top_feature_march | tool-calling | 1/3 | 35785 | 2 |
| top_feature_march | script | 3/3 | 875 | 1 |
| top_feature_march | state | 3/3 | 900 | 1 |
| top_feature_march | data | 2/3 | 1949 | 2 |
| free_api_q2 | thinking-core | 3/3 | 3893 | 3 |
| free_api_q2 | tool-calling | 3/3 | 421300 | 10 |
| free_api_q2 | script | 3/3 | 2261 | 2 |
| free_api_q2 | state | 3/3 | 4517 | 3 |
| free_api_q2 | data | 3/3 | 4095 | 2 |
| overdue_enterprise_usage | thinking-core | 3/3 | 4405 | 3 |
| overdue_enterprise_usage | tool-calling | 3/3 | 380060 | 10 |
| overdue_enterprise_usage | script | 3/3 | 5832 | 4 |
| overdue_enterprise_usage | state | 3/3 | 6184 | 4 |
| overdue_enterprise_usage | data | 2/3 | 6581 | 3 |

