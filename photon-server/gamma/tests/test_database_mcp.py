"""Focused unit tests for database_mcp.py.

Requires the project's FastMCP dependencies (`uv sync --frozen && uv run pytest`
in photon-server/gamma). These tests import database_mcp directly without mocking
FastMCP so runtime behavior is validated against the real package.
"""

import pytest
from fastmcp.exceptions import ToolError

import database_mcp


def test_allowed_explicit_emails_only(monkeypatch):
    monkeypatch.setattr(database_mcp, "ALLOWED", {"alice@gmail.com", "bob@utexas.edu", "@utexas.edu"})

    assert database_mcp.allowed("alice@gmail.com", True) is True
    assert database_mcp.allowed("ALICE@GMAIL.COM", "true") is True
    assert database_mcp.allowed("bob@utexas.edu", True) is True
    # Whole-domain wildcards must never grant access to non-LHR accounts.
    assert database_mcp.allowed("stranger@utexas.edu", True) is False
    assert database_mcp.allowed("alice@gmail.com", False) is False
    assert database_mcp.allowed("alice@gmail.com", "false") is False
    assert database_mcp.allowed("mallory@example.com", True) is False


def test_allowed_rejects_malformed_emails(monkeypatch):
    monkeypatch.setattr(database_mcp, "ALLOWED", {"alice@utexas.edu", "@utexas.edu"})

    assert database_mcp.allowed("utexas.edu", True) is False
    assert database_mcp.allowed("@utexas.edu", True) is False
    assert database_mcp.allowed("alice@", True) is False
    assert database_mcp.allowed("a@b@utexas.edu", True) is False
    assert database_mcp.allowed("", True) is False
    assert database_mcp.allowed(None, True) is False


def test_load_allowed_from_env_ignores_domain_wildcards():
    got = database_mcp.load_allowed(" Alice@Gmail.com , @utexas.edu , bob@utexas.edu , bad-entry ")
    assert got == {"alice@gmail.com", "bob@utexas.edu"}


def test_load_allowed_from_text_file(tmp_path):
    p = tmp_path / "allowed-lhr.txt"
    p.write_text(
        "# Active 2027 LHR Solar members\n"
        "Alice@utexas.edu\n"
        "\n"
        "@utexas.edu  # wildcard must be ignored\n"
        "bob@gmail.com # inline comment\n",
        encoding="utf-8",
    )
    assert database_mcp.load_allowed("", str(p)) == {"alice@utexas.edu", "bob@gmail.com"}


def test_load_allowed_from_roster_csv(tmp_path):
    p = tmp_path / "roster.csv"
    p.write_text(
        "Name,Seasons,Email\n"
        "Alice Smith,2027,Alice@utexas.edu\n"
        "No Email,2027,\n"
        "Eid User,2027,eu123@eid.utexas.edu\n"
        "Wildcard User,2027,@utexas.edu\n"
        "Bob Jones,\"2026, 2027\",bob@gmail.com\n",
        encoding="utf-8",
    )
    assert database_mcp.load_allowed("extra@my.utexas.edu", str(p)) == {
        "alice@utexas.edu",
        "eu123@eid.utexas.edu",
        "bob@gmail.com",
        "extra@my.utexas.edu",
    }
    # Only missing-email and @eid.utexas.edu rows get UT-only name fallback.
    assert database_mcp.load_allowed_ut_names("", str(p)) == {
        "no email",
        "eid user",
    }


def test_allowed_ut_only_name_fallback(monkeypatch):
    monkeypatch.setattr(database_mcp, "ALLOWED", {"alice@gmail.com"})
    monkeypatch.setattr(database_mcp, "ALLOWED_UT_NAMES", {"alperen aydin"})

    # Verified UT domains match exact normalized full name.
    assert database_mcp.allowed("alperen@utexas.edu", True, "Alperen  Aydin") is True
    assert database_mcp.allowed("alperen@my.utexas.edu", "true", "alperen aydin") is True
    # Non-UT domains never match by name.
    assert database_mcp.allowed("alperen@gmail.com", True, "Alperen Aydin") is False
    assert database_mcp.allowed("alperen@example.com", True, "Alperen Aydin") is False
    # Unverified or mismatched names are rejected.
    assert database_mcp.allowed("alperen@utexas.edu", False, "Alperen Aydin") is False
    assert database_mcp.allowed("other@utexas.edu", True, "Someone Else") is False
    assert database_mcp.allowed("other@utexas.edu", True, None) is False


def test_is_loopback_url():
    assert database_mcp._is_loopback_url("http://127.0.0.1:8181") is True
    assert database_mcp._is_loopback_url("http://localhost:8181") is True
    assert database_mcp._is_loopback_url("http://[::1]:8181") is True
    assert database_mcp._is_loopback_url("https://influx.example.com") is False
    assert database_mcp._is_loopback_url("http://150.136.31.14:8181") is False


@pytest.mark.asyncio
async def test_query_read_only_rejects_non_select_and_multi_statement():
    for bad in [
        "DELETE FROM session",
        "INSERT INTO session VALUES (1)",
        "DROP TABLE session",
        "SELECT 1; SELECT 2",
        "SELECT 1; DROP TABLE session",
    ]:
        with pytest.raises(ToolError, match="single SELECT"):
            await database_mcp.query_read_only.fn(bad)
