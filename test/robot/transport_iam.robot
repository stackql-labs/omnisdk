*** Settings ***
Documentation    Exercise the host authentication boundary and policy checks.
Library          Process

*** Test Cases ***
MTLS Identity Resolves And Enforces Read Only Access
    Check Verified Transport    mtls

Postgres Host Requires Verified Login Before Authorisation
    Check Verified Transport    postgres_scram

*** Keywords ***
Check Verified Transport
    [Arguments]    ${mode}
    ${result}=    Run Process    go    test    -count    1    -run    ^TestTransportParity$/^${mode}$    ./public/iam    cwd=${CURDIR}/../..    timeout=2 minutes
    Should Be Equal As Integers    ${result.rc}    0    ${result.stdout} ${result.stderr}
    Should Not Contain    ${result.stdout}    no tests to run
