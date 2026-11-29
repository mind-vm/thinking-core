# thinking-core bench: https://api.eu.edenai.run/v3/

Seed 1 · 120 runs. Tokens are as reported by the endpoint's usage fields. Medians over all runs, failed ones included.

## mistral/devstral-small-latest@eu

| agent | correct | accuracy | median prompt tok | median completion tok | median turns | median tool calls | median wall s | errors |
|---|---:|---:|---:|---:|---:|---:|---:|---:|
| thinking-core | 21/24 | 88% | 2478 | 375 | 2 | 10 | 2.7 | 0 |
| tool-calling | 5/24 | 21% | 45974 | 542 | 5.5 | 6 | 15.6 | 6 |
| script | 24/24 | 100% | 914 | 333 | 1 | 10 | 2.0 | 0 |
| state | 23/24 | 96% | 940 | 301 | 1 | 7.5 | 2.1 | 0 |
| data | 24/24 | 100% | 958 | 286 | 1 | 7 | 2.0 | 0 |

### Per task

| task | agent | correct | median prompt tok | median turns |
|---|---|---:|---:|---:|
| lookup | thinking-core | 3/3 | 993 | 1 |
| lookup | tool-calling | 2/3 | 1479 | 2 |
| lookup | script | 3/3 | 891 | 1 |
| lookup | state | 3/3 | 917 | 1 |
| lookup | data | 3/3 | 923 | 1 |
| overdue_de | thinking-core | 0/3 | 2392 | 2 |
| overdue_de | tool-calling | 0/3 | 30339 | 5 |
| overdue_de | script | 3/3 | 902 | 1 |
| overdue_de | state | 3/3 | 928 | 1 |
| overdue_de | data | 3/3 | 934 | 1 |
| pro_signups_2025 | thinking-core | 3/3 | 985 | 1 |
| pro_signups_2025 | tool-calling | 3/3 | 15954 | 4 |
| pro_signups_2025 | script | 3/3 | 883 | 1 |
| pro_signups_2025 | state | 3/3 | 909 | 1 |
| pro_signups_2025 | data | 3/3 | 1991 | 2 |
| top_enterprise_h1 | thinking-core | 3/3 | 2789 | 2 |
| top_enterprise_h1 | tool-calling | 0/3 | 465434 | 14 |
| top_enterprise_h1 | script | 3/3 | 944 | 1 |
| top_enterprise_h1 | state | 3/3 | 3429 | 3 |
| top_enterprise_h1 | data | 3/3 | 4689 | 3 |
| manager_march | thinking-core | 3/3 | 2669 | 2 |
| manager_march | tool-calling | 0/3 | 176644 | 12 |
| manager_march | script | 3/3 | 926 | 1 |
| manager_march | state | 2/3 | 952 | 1 |
| manager_march | data | 3/3 | 958 | 1 |
| top_feature_march | thinking-core | 3/3 | 1000 | 1 |
| top_feature_march | tool-calling | 0/3 | 45974 | 2 |
| top_feature_march | script | 3/3 | 898 | 1 |
| top_feature_march | state | 3/3 | 924 | 1 |
| top_feature_march | data | 3/3 | 930 | 1 |
| free_api_q2 | thinking-core | 3/3 | 2574 | 2 |
| free_api_q2 | tool-calling | 0/3 | 37099 | 7 |
| free_api_q2 | script | 3/3 | 944 | 1 |
| free_api_q2 | state | 3/3 | 970 | 1 |
| free_api_q2 | data | 3/3 | 976 | 1 |
| overdue_enterprise_usage | thinking-core | 3/3 | 3346 | 2 |
| overdue_enterprise_usage | tool-calling | 0/3 | 344694 | 20 |
| overdue_enterprise_usage | script | 3/3 | 962 | 1 |
| overdue_enterprise_usage | state | 3/3 | 988 | 1 |
| overdue_enterprise_usage | data | 3/3 | 994 | 1 |

