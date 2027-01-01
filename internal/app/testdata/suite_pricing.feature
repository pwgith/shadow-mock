# The suite pricing scenarios the mock engine answers for. They are the ones tagged @in-engine in the
# platform repository (features/11_suite_pricing), where the requirements are.
Feature: Suite pricing in the mock engine

  @SP-B.5 @SP4
  Scenario: Sessions
    Given Acme on Free has 2 live sessions
    When a third is opened
    Then it is refused

  @SP-D.4 @SP-D.5
  Scenario: What counts for a team
    Given a team limit on Shadow Mock
    When shared mock traffic is served by a set the team owns
    Then it counts for the team
    And an unmatched call counts for no team

  @SP-C.4
  Scenario: Mocks at the storage limit
    Given Acme is at its stored data limit
    Then mocks keep answering

  @SP-NF-1 @SP-NF-3
  Scenario: Late refusals
    Then a refusal is at most 60 seconds late
    And checking adds at most 5 ms to a mock call
