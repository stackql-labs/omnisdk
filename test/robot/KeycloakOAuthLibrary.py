"""Run SDK OAuth and workload federation checks against isolated Keycloak."""

from http.client import HTTPException
import json
import os
from pathlib import Path
import subprocess
import time
from urllib.error import URLError
from urllib.request import urlopen


class KeycloakOAuthLibrary:
    ROBOT_LIBRARY_SCOPE = "SUITE"

    def __init__(self):
        self.container = None
        self.root = Path(__file__).resolve().parents[2]

    def start_keycloak(self):
        fixture = self.root / "test/robot/fixtures/omni-test-realm.json"
        self.container = subprocess.check_output([
            "docker", "run", "--detach", "--publish", "127.0.0.1::8080",
            "--mount", f"type=bind,src={fixture},dst=/opt/keycloak/data/import/omni-test-realm.json,readonly",
            "quay.io/keycloak/keycloak:26.8.2", "start-dev", "--import-realm",
        ], text=True).strip()
        address = subprocess.check_output(
            ["docker", "port", self.container, "8080/tcp"], text=True
        ).strip()
        self.issuer = f"http://{address}/realms/omni-test"
        deadline = time.monotonic() + 120
        while time.monotonic() < deadline:
            try:
                with urlopen(self.issuer + "/.well-known/openid-configuration", timeout=2) as response:
                    if json.load(response)["issuer"] == self.issuer:
                        return
            except (URLError, OSError, HTTPException):
                pass
            time.sleep(1)
        logs = subprocess.run(["docker", "logs", self.container], capture_output=True, text=True, timeout=15)
        raise AssertionError("Keycloak realm did not become ready\n" + logs.stdout + logs.stderr)

    def check_sdk_authorization_code_and_refresh(self):
        self._check("^TestKeycloakOAuthSession$")

    def check_workload_federation(self):
        self._check("^TestKeycloakWorkloadFederation$")

    def _check(self, test_pattern):
        result = subprocess.run([
            "go", "test", "./pkg/omnisdk", "-run", test_pattern, "-count=1",
        ], cwd=self.root, env={**os.environ, "OMNI_TEST_KEYCLOAK_ISSUER": self.issuer},
            capture_output=True, text=True, timeout=120)
        if result.returncode:
            raise AssertionError(result.stdout + result.stderr)

    def stop_keycloak(self):
        if self.container:
            subprocess.run(["docker", "rm", "-f", self.container], check=True, capture_output=True)
