*** Settings ***
Documentation     Recursive frontier fan-out and main-query ordering through the public Omni API.
Library           RecursiveLibrary.py
Suite Setup       Build Recursive Runner
Suite Teardown    Clean Recursive Runner

*** Test Cases ***
Recursive Traversal Runs Partitions In Parallel And Honors The Explicit Materialization Barrier
    Recursive Folders    strict

Dependent Rows Flow Before Recursion Finishes By Default
    Recursive Folders    stream
