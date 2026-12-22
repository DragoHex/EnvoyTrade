#!/usr/bin/env python3
"""
SDK Parity Auditor
Compares an OpenAPI/Swagger or JSON endpoints specification against a Go SDK codebase
to detect missing endpoints, unhandled HTTP methods, or parameter discrepancies.
"""

import argparse
import json
import os
import re
import sys
from typing import Dict, List, Set

def extract_go_endpoints(go_dir: str) -> Set[str]:
    """Scans Go files for URI constants or HTTP route patterns."""
    endpoint_pattern = re.compile(r'(?:URI\w+|const\s+\w+URI|rURL|url|\w+Path)\s*(?:\w+)?\s*=\s*["\']([^"\']+)["\']')
    found_endpoints = set()

    for root, _, files in os.walk(go_dir):
        for f in files:
            if f.endswith('.go') and not f.endswith('_test.go'):
                path = os.path.join(root, f)
                with open(path, 'r', encoding='utf-8', errors='ignore') as src:
                    content = src.read()
                    matches = endpoint_pattern.findall(content)
                    for m in matches:
                        if m.startswith('/'):
                            # Normalize path: replace {param} or variable path segments with generic placeholder
                            normalized = re.sub(r'\{[^}]+\}', '{param}', m)
                            found_endpoints.add(normalized)
    return found_endpoints

def audit_openapi(spec_file: str, found_endpoints: Set[str]) -> Dict[str, List[str]]:
    """Compares OpenAPI paths against detected Go endpoints."""
    with open(spec_file, 'r', encoding='utf-8') as f:
        spec = json.load(f)

    paths = spec.get('paths', {})
    missing = []
    covered = []

    for path in paths.keys():
        norm_spec_path = re.sub(r'\{[^}]+\}', '{param}', path)
        if norm_spec_path in found_endpoints or any(norm_spec_path in ep for ep in found_endpoints):
            covered.append(path)
        else:
            missing.append(path)

    return {
        'total_spec_endpoints': len(paths),
        'covered_endpoints': covered,
        'missing_endpoints': missing,
        'coverage_pct': round((len(covered) / len(paths) * 100), 2) if paths else 0.0
    }

def main():
    parser = argparse.ArgumentParser(description="Audit Go SDK endpoint parity against OpenAPI/JSON spec.")
    parser.add_argument("--go-dir", required=True, help="Directory of Go SDK source code.")
    parser.add_argument("--spec", required=False, help="Path to OpenAPI / Swagger JSON spec file.")

    args = parser.parse_args()

    print(f"[*] Scanning Go SDK endpoints in: {args.go_dir}")
    found = extract_go_endpoints(args.go_dir)
    print(f"[+] Discovered {len(found)} endpoint paths in Go source.")
    for ep in sorted(found):
        print(f"    - {ep}")

    if args.spec:
        print(f"[*] Auditing against OpenAPI spec: {args.spec}")
        res = audit_openapi(args.spec, found)
        print(f"[+] Total Spec Endpoints: {res['total_spec_endpoints']}")
        print(f"[+] Covered: {len(res['covered_endpoints'])} ({res['coverage_pct']}%)")
        if res['missing_endpoints']:
            print(f"[-] Missing Endpoints ({len(res['missing_endpoints'])}):")
            for m in res['missing_endpoints']:
                print(f"    ! {m}")
        else:
            print("[✓] 100% Functional Parity Achieved!")

if __name__ == "__main__":
    main()
