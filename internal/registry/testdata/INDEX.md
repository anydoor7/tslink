# People upgrade fixtures

- parent-955b394-people.json: exact registry bytes written by parent 955b394; SHA-256 21f173dacc26b3af34ed35d638109ee92eb7234f4b272bd8e92ed53ac5310a48. Source: independent re-review migration/ascii-apostrophe-upgrade/registry.json.
- parent-955b394-identities.json: exact parent binary output for punctuation, non-ASCII and legacy C1/internal Unicode whitespace; see parent-identities-receipt.json in fix evidence.
- v04/schema1.json, v04/schema3.json: registries the parent commit's writer saves byte for byte; their runtime fingerprints are pinned in internal/runtime/agent_fields_test.go.
