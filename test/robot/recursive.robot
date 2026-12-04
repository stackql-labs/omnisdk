*** Settings ***
Documentation     Recursive frontier fan-out and main-query ordering through the public Omni API.
Library           RecursiveLibrary.py
Suite Setup       Build Recursive Runner
Suite Teardown    Clean Recursive Runner

*** Test Cases ***
Recursive Traversal Runs Partitions In Parallel And Enforces The Default Barrier
    Recursive Folders    strict

Independent Main Work Runs Ahead When Explicitly Allowed
    Recursive Folders    overlap
