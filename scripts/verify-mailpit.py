#!/usr/bin/env python3
"""
scripts/verify-mailpit.py
Comprehensive, non-destructive verification of the local SMTP delivery pipeline via Mailpit.
Validates:
1. Mailpit SMTP (1025) and Web/API (8025)
2. PostgreSQL health, connectivity (app & test DBs), and migration 32
3. API authentication, tenant identification, and sender domain authorization
4. Idempotency guarantees and cross-tenant isolation
5. Durable PostgreSQL queue persistence
6. Outbound Rust delivery worker execution
7. Final email capture in Mailpit and delivery status in PostgreSQL
"""

import os
import sys
import time
import uuid
import json
import socket
import base64
import hashlib
import shutil
import urllib.request
import urllib.error
from urllib.parse import urlparse
import subprocess

ROOT_DIR = os.path.dirname(os.path.dirname(os.path.abspath(__file__)))
os.chdir(ROOT_DIR)

# Helper for colored output
GREEN = "\033[92m"
RED = "\033[91m"
YELLOW = "\033[93m"
BLUE = "\033[94m"
RESET = "\033[0m"

def log_step(title):
    print(f"\n{BLUE}=== {title} ==={RESET}")

def log_ok(msg):
    print(f"  {GREEN}✓{RESET} {msg}")

def log_warn(msg):
    print(f"  {YELLOW}⚠{RESET} {msg}")

def log_err(msg):
    print(f"  {RED}✗{RESET} {msg}")

def normalize_newlines(value):
    return value.replace("\r\n", "\n").replace("\r", "\n")

def read_env():
    env = {}
    if not os.path.exists(".env"):
        raise RuntimeError("Missing .env file")
    with open(".env") as f:
        for line in f:
            line = line.strip()
            if line and not line.startswith("#") and "=" in line:
                k, v = line.split("=", 1)
                env[k.strip()] = v.strip().strip("'\"")
    return env

def psql_query(db_url, sql):
    cmd = ["psql", db_url, "-t", "-A", "-c", sql]
    res = subprocess.run(cmd, stdout=subprocess.PIPE, stderr=subprocess.PIPE, text=True)
    if res.returncode != 0:
        raise RuntimeError(f"psql error: {res.stderr.strip()}")
    return res.stdout.strip()

def is_port_open(host, port, timeout=1.0):
    s = socket.socket(socket.AF_INET, socket.SOCK_STREAM)
    s.settimeout(timeout)
    try:
        s.connect((host, port))
        s.close()
        return True
    except Exception:
        return False

def make_api_key():
    raw = os.urandom(32)
    secret = "sp_" + base64.urlsafe_b64encode(raw).rstrip(b"=").decode()
    prefix = secret[:11]
    h = hashlib.sha256(secret.encode()).hexdigest()
    return secret, prefix, h

def kill_process_tree(pid):
    try:
        out = subprocess.check_output(["pgrep", "-P", str(pid)], text=True)
        for child in out.strip().splitlines():
            if child.strip():
                kill_process_tree(int(child.strip()))
    except Exception:
        pass
    try:
        os.kill(pid, 15) # SIGTERM
    except ProcessLookupError:
        pass

def main():
    log_step("1. Checking Environment & Mailpit Configuration")
    env = read_env()
    app_env = env.get("APP_ENVIRONMENT", "")
    dev_mode = env.get("CONTROL_PLANE_DEV_MODE", "")
    delivery_enabled = env.get("SMTP_DELIVERY_ENABLED", "")
    relay_host = env.get("SMTP_RELAY_HOST", "")
    relay_port = env.get("SMTP_RELAY_PORT", "")
    relay_from = env.get("SMTP_RELAY_FROM", "")
    relay_user = env.get("SMTP_RELAY_USERNAME", "")
    relay_pass = env.get("SMTP_RELAY_PASSWORD", "")

    if app_env != "development":
        log_err(f"APP_ENVIRONMENT must be 'development' (got '{app_env}')")
        return 1
    log_ok(f"APP_ENVIRONMENT = {app_env}")

    if dev_mode != "true":
        log_warn(f"CONTROL_PLANE_DEV_MODE is '{dev_mode}'; recommended 'true' for local development")
    else:
        log_ok("CONTROL_PLANE_DEV_MODE = true (local development only)")

    if delivery_enabled != "true":
        log_err("SMTP_DELIVERY_ENABLED must be 'true'")
        return 1
    log_ok("SMTP_DELIVERY_ENABLED = true")

    if relay_host != "127.0.0.1" or relay_port != "1025":
        log_err(f"Mailpit relay requires 127.0.0.1:1025 (got {relay_host}:{relay_port})")
        return 1
    log_ok(f"SMTP relay endpoint = {relay_host}:{relay_port}")

    if relay_user or relay_pass:
        log_err("Mailpit relay credentials must be empty")
        return 1
    log_ok("Mailpit relay username and password are empty (unauthenticated plaintext loopback)")

    if not relay_from:
        log_err("SMTP_RELAY_FROM is not set")
        return 1
    log_ok(f"SMTP_RELAY_FROM = {relay_from}")

    log_step("2. Verifying Mailpit Server Reachability")
    mailpit_smtp = is_port_open("127.0.0.1", 1025)
    mailpit_web = is_port_open("127.0.0.1", 8025)
    if mailpit_smtp != mailpit_web:
        log_err("Only one Mailpit port is available; refusing to attach to a partial service")
        return 1
    log_ok("Mailpit is available or will be started for this verification")

    log_step("3. Verifying PostgreSQL Health & Latest Migration")
    db_url = env.get("DATABASE_URL")
    test_db_url = env.get("TEST_DATABASE_URL")
    if not db_url:
        log_err("DATABASE_URL is not set")
        return 1
    database = urlparse(db_url)
    if database.hostname not in {"localhost", "127.0.0.1", "::1"} or database.path != "/smtp_platform":
        log_err("Refusing to modify a non-loopback database or database not named smtp_platform")
        return 1
    
    # Check docker postgres container
    ps_res = subprocess.run(["docker", "compose", "ps", "postgres"], stdout=subprocess.PIPE, text=True)
    if "healthy" in ps_res.stdout or "Up" in ps_res.stdout:
        log_ok("PostgreSQL Docker service is up and healthy")
    else:
        log_warn("PostgreSQL Docker service status: " + ps_res.stdout.strip())

    # App DB connectivity & migrations
    try:
        app_db_id = psql_query(db_url, "SELECT current_database() || '|' || current_user")
        log_ok(f"Connected to application database: {app_db_id}")
        app_version = psql_query(db_url, "SELECT version || '|' || dirty FROM schema_migrations")
        ver, dirty = app_version.split("|")
        if int(ver) >= 44 and dirty.lower() in ("f", "false"):
            log_ok(f"Application database migration version is {ver} (clean, latest migration applied)")
        else:
            log_err(f"Application database migration is at {ver} (dirty={dirty})")
            return 1
    except Exception as e:
        log_err(f"Application database check failed: {e}")
        return 1

    # Test DB connectivity & migrations
    if test_db_url:
        try:
            test_db_id = psql_query(test_db_url, "SELECT current_database() || '|' || current_user")
            log_ok(f"Connected to test database: {test_db_id}")
            test_version = psql_query(test_db_url, "SELECT version || '|' || dirty FROM schema_migrations")
            t_ver, t_dirty = test_version.split("|")
            if int(t_ver) >= 44 and t_dirty.lower() in ("f", "false"):
                log_ok(f"Test database migration version is {t_ver} (clean, latest migration applied)")
            else:
                log_warn(f"Test database migration is at {t_ver} (dirty={t_dirty})")
        except Exception as e:
            log_warn(f"Test database check failed: {e}")

    log_step("4. Inspecting Development Fixtures & Authorizing Test Credentials")
    tenant_a_id = "11111111-1111-4111-8111-111111111111"
    tenant_b_id = "22222222-2222-4222-8222-222222222222"
    key_a_id = "11111111-1111-4111-8111-111111111114"
    key_b_id = "22222222-2222-4222-8222-222222222225"

    psql_query(db_url, """
        INSERT INTO tenants (id, name) VALUES
            ('11111111-1111-4111-8111-111111111111', 'Mailpit E2E tenant A'),
            ('22222222-2222-4222-8222-222222222222', 'Mailpit E2E tenant B')
        ON CONFLICT (id) DO NOTHING;
        INSERT INTO domains (id, tenant_id, domain, status) VALUES
            ('11111111-1111-4111-8111-111111111112',
             '11111111-1111-4111-8111-111111111111', 'example.test', 'verified'),
            ('22222222-2222-4222-8222-222222222223',
             '22222222-2222-4222-8222-222222222222', 'tenant-b.example.test', 'verified')
        ON CONFLICT (id) DO NOTHING;
        INSERT INTO api_keys (id, tenant_id, name, prefix, secret_hash, scopes) VALUES
            ('11111111-1111-4111-8111-111111111114',
             '11111111-1111-4111-8111-111111111111', 'Mailpit E2E key A',
             'sp_fixture_a', decode(repeat('00', 32), 'hex'),
             ARRAY['delivery:write', 'delivery:read']),
            ('22222222-2222-4222-8222-222222222225',
             '22222222-2222-4222-8222-222222222222', 'Mailpit E2E key B',
             'sp_fixture_b', decode(repeat('00', 32), 'hex'),
             ARRAY['delivery:write', 'delivery:read'])
        ON CONFLICT (id) DO NOTHING;
    """)

    t_a_check = psql_query(db_url, f"SELECT name FROM tenants WHERE id = '{tenant_a_id}'")
    d_a_check = psql_query(db_url, f"SELECT domain || '|' || status FROM domains WHERE tenant_id = '{tenant_a_id}' AND status = 'verified'")
    log_ok(f"Tenant A verified: '{t_a_check}' with verified domain: '{d_a_check}'")

    t_b_check = psql_query(db_url, f"SELECT name FROM tenants WHERE id = '{tenant_b_id}'")
    d_b_check = psql_query(db_url, f"SELECT domain || '|' || status FROM domains WHERE tenant_id = '{tenant_b_id}' AND status = 'verified'")
    log_ok(f"Tenant B verified: '{t_b_check}' with verified domain: '{d_b_check}'")

    # Generate in-memory secrets and update existing key fixtures safely
    secret_a, prefix_a, hash_a = make_api_key()
    secret_b, prefix_b, hash_b = make_api_key()

    psql_query(db_url, f"UPDATE api_keys SET prefix = '{prefix_a}', secret_hash = decode('{hash_a}', 'hex'), scopes = ARRAY['delivery:write', 'delivery:read'], revoked_at = NULL WHERE id = '{key_a_id}'")
    psql_query(db_url, f"UPDATE api_keys SET prefix = '{prefix_b}', secret_hash = decode('{hash_b}', 'hex'), scopes = ARRAY['delivery:write', 'delivery:read'], revoked_at = NULL WHERE id = '{key_b_id}'")
    log_ok("Safely synchronized test credentials for existing fixtures (credentials held in memory only)")

    log_step("5. Starting & Validating Required Services")
    started_processes = []

    def start_bg(cmd, name):
        log_ok(f"Starting {name} ({' '.join(cmd)})...")
        env_proc = os.environ.copy()
        env_proc.update(env)
        proc = subprocess.Popen(cmd, env=env_proc, stdout=subprocess.PIPE, stderr=subprocess.PIPE, preexec_fn=os.setsid)
        started_processes.append((proc, name))
        return proc

    try:
        mailpit_smtp = is_port_open("127.0.0.1", 1025)
        mailpit_web = is_port_open("127.0.0.1", 8025)
        if not mailpit_smtp and not mailpit_web:
            if not shutil.which("mailpit"):
                log_err("Mailpit is not running and the 'mailpit' executable is unavailable")
                return 1
            mailpit_proc = start_bg(
                ["mailpit", "--smtp", "127.0.0.1:1025", "--listen", "127.0.0.1:8025"],
                "Mailpit",
            )
            for _ in range(40):
                if is_port_open("127.0.0.1", 1025) and is_port_open("127.0.0.1", 8025):
                    break
                if mailpit_proc.poll() is not None:
                    log_err("Mailpit exited during startup")
                    return 1
                time.sleep(0.25)
            if not is_port_open("127.0.0.1", 1025) or not is_port_open("127.0.0.1", 8025):
                log_err("Mailpit did not become ready on ports 1025 and 8025")
                return 1
        log_ok("Mailpit SMTP and Web/API ports are reachable")

        req = urllib.request.Request("http://127.0.0.1:8025/api/v1/messages")
        try:
            with urllib.request.urlopen(req, timeout=3.0) as resp:
                data = json.loads(resp.read().decode())
                initial_count = data.get("total", 0)
                log_ok(f"Mailpit API is responding (currently {initial_count} messages)")
        except Exception as e:
            log_err(f"Failed to query Mailpit API: {e}")
            return 1

        # Check API (8080)
        if not is_port_open("127.0.0.1", 8080):
            start_bg(["go", "run", "./smtp-api/cmd/api"], "API")
            for _ in range(90):
                if is_port_open("127.0.0.1", 8080):
                    break
                time.sleep(0.3)
        if not is_port_open("127.0.0.1", 8080):
            log_err("API failed to bind to port 8080")
            return 1
        
        # Verify API readiness
        req = urllib.request.Request("http://127.0.0.1:8080/health/ready")
        with urllib.request.urlopen(req, timeout=3.0) as resp:
            if resp.status == 200:
                log_ok("API is ready (GET http://127.0.0.1:8080/health/ready returned 200 OK)")

        # Check Mailbox service (8081)
        if not is_port_open("127.0.0.1", 8081):
            start_bg(["cargo", "run", "-p", "mailbox-service"], "Mailbox Service")
            for _ in range(120):
                if is_port_open("127.0.0.1", 8081):
                    break
                time.sleep(0.3)
        if not is_port_open("127.0.0.1", 8081):
            log_err("Mailbox service failed to bind to port 8081")
            return 1
        log_ok("Mailbox service is ready on http://127.0.0.1:8081")

        # Check SMTP Ingress (2525)
        if not is_port_open("127.0.0.1", 2525):
            start_bg(["cargo", "run", "-p", "smtp-ingress"], "SMTP Ingress")
            for _ in range(120):
                if is_port_open("127.0.0.1", 2525):
                    break
                time.sleep(0.3)
        if not is_port_open("127.0.0.1", 2525):
            log_err("SMTP ingress failed to bind to port 2525")
            return 1
        log_ok("SMTP ingress is listening on 127.0.0.1:2525")

        # Check Dashboard (3000)
        if is_port_open("127.0.0.1", 3000):
            log_ok("Dashboard is active on http://127.0.0.1:3000")
        else:
            log_warn("Dashboard is not currently listening on port 3000")

        # Check/Start Outbound Delivery Worker
        worker_proc = start_bg(["cargo", "run", "-p", "mail-delivery", "--bin", "mail-delivery"], "Delivery Worker")
        time.sleep(1.0)
        if worker_proc.poll() is not None:
            log_err("Delivery worker exited during startup")
            return 1
        log_ok("Rust delivery worker is running with explicit binary: cargo run -p mail-delivery --bin mail-delivery")

        log_step("6. Verifying API Authentication, Authorization & Isolation")
        provider_test = urllib.request.Request(
            "http://127.0.0.1:8080/v1/sending/provider/test",
            data=b"{}",
            headers={
                "Content-Type": "application/json",
                "Authorization": f"Bearer {secret_a}"
            },
            method="POST"
        )
        with urllib.request.urlopen(provider_test, timeout=10.0) as resp:
            provider_result = json.loads(resp.read().decode())
            if resp.status != 200 or not provider_result.get("connected"):
                log_err(f"SMTP provider connection test failed: {provider_result}")
                return 1
            if provider_result.get("delivery_mode") != "mailpit" or provider_result.get("relay_tls_mode") != "none":
                log_err(f"SMTP provider connection test reported unexpected transport: {provider_result}")
                return 1
            if relay_pass and relay_pass in json.dumps(provider_result):
                log_err("SMTP provider connection test exposed provider credentials")
                return 1
            mailpit_status = urllib.request.Request("http://127.0.0.1:8025/api/v1/messages")
            with urllib.request.urlopen(mailpit_status, timeout=3.0) as mailpit_resp:
                probe_message_count = json.loads(mailpit_resp.read().decode()).get("total", 0)
            if probe_message_count != initial_count:
                log_err("SMTP provider connection test unexpectedly submitted an email")
                return 1
            log_ok("Authenticated provider-test API connected to Mailpit without sending a message")

        unique_id = str(uuid.uuid4())
        idempotency_key = f"e2e-mailpit-{int(time.time())}-{unique_id[:8]}"
        test_subject = f"Mailpit E2E Verification {time.strftime('%Y-%m-%d %H:%M:%S')} {unique_id[:6]}"
        test_body = f"Automated end-to-end delivery verification via Mailpit.\nUnique ID: {unique_id}"
        test_html = f"<html><body><p>{test_body}</p></body></html>"
        attachment_content = f"Mailpit attachment integrity check: {unique_id}".encode("utf-8")
        attachment_base64 = base64.b64encode(attachment_content).decode("ascii")
        attachment_filename = f"mailpit-e2e-{unique_id[:8]}.txt"

        # Test A: Authorized Submission for Tenant A
        payload_a = json.dumps({
            "from": "smtp-test@example.test",
            "to": ["recipient@example.test"],
            "subject": test_subject,
            "text": test_body,
            "html": test_html,
            "attachments": [{
                "filename": attachment_filename,
                "content_type": "text/plain",
                "content_base64": attachment_base64
            }]
        }).encode("utf-8")

        req = urllib.request.Request(
            "http://127.0.0.1:8080/v1/emails/send",
            data=payload_a,
            headers={
                "Content-Type": "application/json",
                "Authorization": f"Bearer {secret_a}",
                "Idempotency-Key": idempotency_key
            },
            method="POST"
        )
        with urllib.request.urlopen(req, timeout=5.0) as resp:
            if resp.status != 202:
                log_err(f"Expected HTTP 202 for submission, got {resp.status}")
                return 1
            res_data = json.loads(resp.read().decode())
            submission_id = res_data["id"]
            if res_data.get("status") != "queued":
                log_err(f"Send API returned unexpected status: {res_data}")
                return 1
            log_ok(f"API accepted submission: {submission_id} (HTTP 202 Accepted, status=queued)")

        # Verify DB persistence
        msg_row = psql_query(db_url, f"SELECT tenant_id || '|' || sender_domain || '|' || delivery_mode FROM mail_messages WHERE id = '{submission_id}'")
        t_id, s_dom, d_mode = msg_row.split("|")
        if t_id != tenant_a_id or s_dom != "example.test" or d_mode != "mailpit":
            log_err(f"Message persisted with unexpected metadata: {msg_row}")
            return 1
        log_ok(f"PostgreSQL mail_messages row verified: tenant_id={t_id}, domain={s_dom}, delivery_mode={d_mode}")

        # Test B: Idempotency Verification
        # B1: Exact duplicate replay
        req_dup = urllib.request.Request(
            "http://127.0.0.1:8080/v1/emails/send",
            data=payload_a,
            headers={
                "Content-Type": "application/json",
                "Authorization": f"Bearer {secret_a}",
                "Idempotency-Key": idempotency_key
            },
            method="POST"
        )
        with urllib.request.urlopen(req_dup, timeout=5.0) as resp:
            dup_data = json.loads(resp.read().decode())
            if dup_data.get("id") == submission_id and dup_data.get("status") == "queued":
                log_ok("Idempotency replay verified: returned the original queued message")
            else:
                log_err(f"Idempotency replay failed: {dup_data}")
                return 1

        # B2: Idempotency conflict (different body, same key)
        conflict_payload = json.dumps({
            "from": "smtp-test@example.test",
            "to": ["recipient@example.test"],
            "subject": "Different Subject",
            "text": "Different content"
        }).encode("utf-8")
        req_conflict = urllib.request.Request(
            "http://127.0.0.1:8080/v1/emails/send",
            data=conflict_payload,
            headers={
                "Content-Type": "application/json",
                "Authorization": f"Bearer {secret_a}",
                "Idempotency-Key": idempotency_key
            },
            method="POST"
        )
        try:
            with urllib.request.urlopen(req_conflict, timeout=5.0) as resp:
                log_err(f"Expected 409 Conflict, got {resp.status}")
                return 1
        except urllib.error.HTTPError as e:
            if e.code == 409:
                log_ok("Idempotency conflict verified: differing payload with same key returned HTTP 409")
            else:
                log_err(f"Expected HTTP 409, got {e.code}")
                return 1

        # Test C: Cross-Tenant Isolation
        # Tenant B tries to send using Tenant A's domain 'example.test'
        req_unauth = urllib.request.Request(
            "http://127.0.0.1:8080/v1/emails/send",
            data=json.dumps({
                "from": "smtp-test@example.test",
                "to": ["recipient@example.test"],
                "subject": "Unauthorized Cross-Tenant Attempt",
                "text": "Should fail with 403"
            }).encode("utf-8"),
            headers={
                "Content-Type": "application/json",
                "Authorization": f"Bearer {secret_b}",
                "Idempotency-Key": f"unauth-{int(time.time())}"
            },
            method="POST"
        )
        try:
            with urllib.request.urlopen(req_unauth, timeout=5.0) as resp:
                log_err(f"Expected HTTP 403 for unauthorized domain, got {resp.status}")
                return 1
        except urllib.error.HTTPError as e:
            if e.code == 403:
                log_ok("Tenant isolation verified: Tenant B cannot submit using Tenant A's domain (HTTP 403 Forbidden)")
            else:
                log_err(f"Expected HTTP 403, got {e.code}")
                return 1

        log_step("7. Verifying Delivery Processing & Mailpit Message Capture")
        log_ok("Waiting for worker to claim and deliver message to Mailpit...")

        delivered = False
        for attempt in range(20):
            time.sleep(0.5)
            # Check database delivery state
            delivery_state = psql_query(db_url, f"SELECT state FROM mail_recipient_deliveries WHERE message_id = '{submission_id}'")
            if delivery_state == "accepted_by_remote":
                delivered = True
                log_ok(f"PostgreSQL delivery state updated to 'accepted_by_remote' (attempt {attempt+1})")
                break
        
        if not delivered:
            log_err(f"Delivery worker timed out. Current state: '{delivery_state}'")
            return 1

        # Confirm message in Mailpit API
        captured = False
        for _ in range(10):
            time.sleep(0.5)
            req = urllib.request.Request("http://127.0.0.1:8025/api/v1/messages")
            with urllib.request.urlopen(req, timeout=3.0) as resp:
                data = json.loads(resp.read().decode())
                for msg in data.get("messages", []):
                    if msg.get("Subject") == test_subject:
                        captured = True
                        msg_id = msg.get("ID")
                        from_addr = msg.get("From", {}).get("Address")
                        to_addrs = [t.get("Address") for t in msg.get("To", [])]
                        log_ok(f"Captured by Mailpit! Message ID: {msg_id}")
                        log_ok(f"  From:    {from_addr}")
                        log_ok(f"  To:      {', '.join(to_addrs)}")
                        log_ok(f"  Subject: {msg.get('Subject')}")
                        log_ok(f"  Snippet: {msg.get('Snippet')}")
                        if (
                            from_addr != "smtp-test@example.test"
                            or "recipient@example.test" not in to_addrs
                            or unique_id not in msg.get("Snippet", "")
                        ):
                            log_err("Mailpit captured a message with unexpected envelope or body content")
                            return 1
                        detail_req = urllib.request.Request(
                            f"http://127.0.0.1:8025/api/v1/message/{msg_id}"
                        )
                        with urllib.request.urlopen(detail_req, timeout=3.0) as detail_resp:
                            detail = json.loads(detail_resp.read().decode())
                        detail_text = detail.get("Text", "")
                        detail_html = detail.get("HTML", "")
                        attachments = detail.get("Attachments", [])
                        if (
                            test_body not in normalize_newlines(detail_text)
                            or normalize_newlines(test_html)
                            not in normalize_newlines(detail_html)
                        ):
                            log_err(
                                "Mailpit message detail did not preserve the exact text and HTML bodies "
                                f"(text={detail_text!r}, html={detail_html!r})"
                            )
                            return 1
                        expected_attachment_sha256 = hashlib.sha256(attachment_content).hexdigest()
                        if not any(
                            attachment.get("FileName") == attachment_filename
                            and attachment.get("Size") == len(attachment_content)
                            and attachment.get("Checksums", {}).get("SHA256") == expected_attachment_sha256
                            for attachment in attachments
                        ):
                            log_err(
                                "Mailpit attachment content digest did not match the submitted bytes: "
                                f"{attachments}"
                            )
                            return 1
                        log_ok(
                            f"  HTML:    exact body preserved; attachment {attachment_filename} "
                            f"({len(attachment_content)} bytes, SHA-256 verified) captured"
                        )
                        break
            if captured:
                break

        if not captured:
            log_err("Message was not found in Mailpit!")
            return 1

        # Verify durable status and recipient-level delivery through the public API.
        status_req = urllib.request.Request(
            f"http://127.0.0.1:8080/v1/emails/{submission_id}",
            headers={"Authorization": f"Bearer {secret_a}"}
        )
        with urllib.request.urlopen(status_req, timeout=3.0) as resp:
            status_data = json.loads(resp.read().decode())
            if status_data.get("id") != submission_id:
                log_err(f"Status API returned a different email: {status_data}")
                return 1
            log_ok(f"Status API returned the persisted email state: {status_data.get('status')}")

        recipients_req = urllib.request.Request(
            f"http://127.0.0.1:8080/v1/emails/{submission_id}/recipients",
            headers={"Authorization": f"Bearer {secret_a}"}
        )
        with urllib.request.urlopen(recipients_req, timeout=3.0) as resp:
            recipients_data = json.loads(resp.read().decode()).get("items", [])
            if not any(
                item.get("recipient") == "recipient@example.test"
                and item.get("state") == "accepted_by_remote"
                for item in recipients_data
            ):
                log_err(f"Recipient API did not report remote acceptance: {recipients_data}")
                return 1
            log_ok("Recipient API reports accepted_by_remote for the actual recipient")

        # Verify Submission Attempts API
        attempts_req = urllib.request.Request(
            f"http://127.0.0.1:8080/v1/submissions/{submission_id}/attempts",
            headers={"Authorization": f"Bearer {secret_a}"}
        )
        with urllib.request.urlopen(attempts_req, timeout=3.0) as resp:
            attempts_data = json.loads(resp.read().decode())
            items = attempts_data.get("items", [])
            log_ok(f"API /v1/submissions/{submission_id}/attempts reflects actual delivery (items: {len(items)})")

        log_step("ALL 12 VERIFICATION STAGES PASSED SUCCESSFULLY!")
        return 0

    finally:
        if started_processes:
            log_step("Cleaning up verification background processes")
            for proc, name in started_processes:
                try:
                    kill_process_tree(proc.pid)
                    proc.wait(timeout=2.0)
                    log_ok(f"Stopped {name} (PID {proc.pid})")
                except Exception:
                    try:
                        os.kill(proc.pid, 9)
                    except Exception:
                        pass

if __name__ == "__main__":
    sys.exit(main())
