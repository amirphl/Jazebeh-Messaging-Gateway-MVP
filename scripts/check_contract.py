#!/usr/bin/env python3
import json, pathlib
import yaml
from jsonschema import Draft202012Validator, FormatChecker
ROOT=pathlib.Path(__file__).resolve().parents[1]
spec=yaml.safe_load((ROOT/'openapi-mvp.yaml').read_text())
fixtures=json.loads((ROOT/'testdata/wire-fixtures.json').read_text())
for name, data in fixtures.items():
    root={'$ref':'#/components/schemas/'+name,'components':spec['components']}
    Draft202012Validator(root,format_checker=FormatChecker()).validate(data)
    if name in ('MessageDetail','MessageReportPage','MessageSummaryReport'):
        assert 'amount_toman' not in json.dumps(data), 'MVP must not fabricate finance'
print(f'Validated {len(fixtures)} golden wire fixtures against OpenAPI 3.1 schemas')
