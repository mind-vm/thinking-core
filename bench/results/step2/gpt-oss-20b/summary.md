# thinking-core bench: https://api.eu.edenai.run/v3/

Seed 1 · 120 runs. Tokens are as reported by the endpoint's usage fields. Medians over all runs, failed ones included.

## flexai/gpt-oss-20b@eu

| agent | correct | accuracy | median prompt tok | median completion tok | median turns | median tool calls | median wall s | errors |
|---|---:|---:|---:|---:|---:|---:|---:|---:|
| thinking-core | 24/24 | 100% | 1052 | 681 | 1 | 8 | 5.6 | 0 |
| tool-calling | 5/24 | 21% | 35874 | 5171 | 4 | 3 | 51.7 | 0 |
| script | 24/24 | 100% | 925 | 579 | 1 | 7 | 5.3 | 0 |
| state | 23/24 | 96% | 951 | 513 | 1 | 9 | 4.5 | 0 |
| data | 23/24 | 96% | 957 | 639 | 1 | 9.5 | 4.9 | 0 |

### Per task

| task | agent | correct | median prompt tok | median turns |
|---|---|---:|---:|---:|
| lookup | thinking-core | 3/3 | 2135 | 2 |
| lookup | tool-calling | 3/3 | 1205 | 2 |
| lookup | script | 3/3 | 906 | 1 |
| lookup | state | 3/3 | 932 | 1 |
| lookup | data | 3/3 | 938 | 1 |
| overdue_de | thinking-core | 3/3 | 1017 | 1 |
| overdue_de | tool-calling | 0/3 | 23903 | 4 |
| overdue_de | script | 3/3 | 915 | 1 |
| overdue_de | state | 3/3 | 941 | 1 |
| overdue_de | data | 3/3 | 947 | 1 |
| pro_signups_2025 | thinking-core | 3/3 | 999 | 1 |
| pro_signups_2025 | tool-calling | 2/3 | 13946 | 4 |
| pro_signups_2025 | script | 3/3 | 897 | 1 |
| pro_signups_2025 | state | 3/3 | 923 | 1 |
| pro_signups_2025 | data | 3/3 | 929 | 1 |
| top_enterprise_h1 | thinking-core | 3/3 | 1053 | 1 |
| top_enterprise_h1 | tool-calling | 0/3 | 52163 | 6 |
| top_enterprise_h1 | script | 3/3 | 951 | 1 |
| top_enterprise_h1 | state | 3/3 | 977 | 1 |
| top_enterprise_h1 | data | 3/3 | 983 | 1 |
| manager_march | thinking-core | 3/3 | 2454 | 2 |
| manager_march | tool-calling | 0/3 | 159122 | 11 |
| manager_march | script | 3/3 | 936 | 1 |
| manager_march | state | 2/3 | 962 | 1 |
| manager_march | data | 3/3 | 968 | 1 |
| top_feature_march | thinking-core | 3/3 | 2271 | 2 |
| top_feature_march | tool-calling | 0/3 | 35874 | 2 |
| top_feature_march | script | 3/3 | 912 | 1 |
| top_feature_march | state | 3/3 | 938 | 1 |
| top_feature_march | data | 3/3 | 944 | 1 |
| free_api_q2 | thinking-core | 3/3 | 1051 | 1 |
| free_api_q2 | tool-calling | 0/3 | 25547 | 3 |
| free_api_q2 | script | 3/3 | 949 | 1 |
| free_api_q2 | state | 3/3 | 975 | 1 |
| free_api_q2 | data | 3/3 | 981 | 1 |
| overdue_enterprise_usage | thinking-core | 3/3 | 1066 | 1 |
| overdue_enterprise_usage | tool-calling | 0/3 | 125011 | 4 |
| overdue_enterprise_usage | script | 3/3 | 964 | 1 |
| overdue_enterprise_usage | state | 3/3 | 990 | 1 |
| overdue_enterprise_usage | data | 2/3 | 996 | 1 |

