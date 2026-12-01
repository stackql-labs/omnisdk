*** Settings ***
Documentation     Browser authorization code with PKCE and session refresh against real Keycloak.
Library           KeycloakOAuthLibrary.py
Suite Setup       Start Keycloak
Suite Teardown    Stop Keycloak
Test Tags         keycloak

*** Test Cases ***
Omni Logs In And Refreshes A Keycloak Session
    Check SDK Authorization Code And Refresh

Keycloak Workload Assertion Is Exchanged Before The API Call
    Check Workload Federation
