#!/usr/bin/env python3
"""Verify the installed worker identity with isolated Redis and HTTP fixtures.

Run explicitly as root on the judge host. No business queue, bucket or database
is changed. The installed binary and real isolate helper execute ordinary test
programs; fixture workers use box 980 onward, separate from the live service.
"""
from contextlib import ExitStack
from datetime import datetime, timezone
import hashlib
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer
import io
import json
import os
from pathlib import Path
import pwd
import grp
import subprocess
import sys
import tempfile
import threading
import time
from urllib.parse import urlsplit
import uuid

PROJECT = Path(__file__).resolve().parents[2]
sys.path.insert(0, str(PROJECT / "deploy"))
from prepare import dotenv


def read_s3_http_body(reader, headers):
    """Decode HTTP transfer framing, leaving any S3 aws-chunked framing intact."""
    if "chunked" not in headers.get("Transfer-Encoding", "").lower():
        return reader.read(int(headers.get("Content-Length", "0")))
    body = bytearray()
    while True:
        line = reader.readline()
        if not line.endswith(b"\r\n"):
            raise ValueError("invalid HTTP chunk header")
        try:
            size = int(line[:-2].split(b";", 1)[0], 16)
        except ValueError as error:
            raise ValueError("invalid HTTP chunk size") from error
        if size == 0:
            while reader.readline() not in (b"\r\n", b""):
                pass
            break
        chunk = reader.read(size)
        if len(chunk) != size or reader.read(2) != b"\r\n":
            raise ValueError("truncated HTTP chunk")
        body.extend(chunk)
    return bytes(body)


def decode_s3_aws_chunks(data):
    """Decode S3's signed payload framing after HTTP transfer decoding."""
    body = bytearray()
    offset = 0
    while True:
        end = data.find(b"\r\n", offset)
        if end < 0:
            raise ValueError("invalid S3 chunk header")
        try:
            size = int(data[offset:end].split(b";", 1)[0], 16)
        except ValueError as error:
            raise ValueError("invalid S3 chunk size") from error
        offset = end + 2
        if size == 0:
            break
        chunk = data[offset:offset + size]
        if len(chunk) != size or data[offset + size:offset + size + 2] != b"\r\n":
            raise ValueError("truncated S3 chunk")
        body.extend(chunk)
        offset += size + 2
    return bytes(body)


def stop_child(process):
    if process.poll() is None:
        process.terminate()
        try:
            process.wait(timeout=10)
        except subprocess.TimeoutExpired:
            process.kill()
            process.wait(timeout=5)


def verify(release_path="/opt/hsoj-judge/current"):
    if os.geteuid() != 0:
        raise SystemExit("Run explicitly with sudo on an installed judge host")
    account = pwd.getpwnam("hsoj-judge")
    isolate_group = grp.getgrnam("isolate").gr_gid
    release = Path(release_path).resolve(strict=True)
    installed = dotenv("/etc/hsoj/judge.env")
    destination = Path("/var/lib/hsoj-maintenance/hardening-2026-10-14") / ("verification-" + datetime.now(timezone.utc).strftime("%Y%m%dT%H%M%SZ") + "-" + uuid.uuid4().hex[:8])
    destination.mkdir(mode=0o700)
    objects, artifact_objects, expected, results, modes = {}, {}, {}, {}, {}
    os.umask(0o077)

    class Objects(BaseHTTPRequestHandler):
        def log_message(self, *_):
            pass

        def do_HEAD(self):
            self.do_GET()

        def do_GET(self):
            request = urlsplit(self.path)
            if request.query == "location=":
                data = b'<LocationConstraint xmlns="http://s3.amazonaws.com/doc/2006-03-01/">us-east-1</LocationConstraint>'
            elif request.path.startswith("/fixture-artifacts/"):
                data = artifact_objects.get(request.path.removeprefix("/fixture-artifacts/"))
            else:
                data = objects.get(request.path.removeprefix("/fixture/"))
            if data is None:
                self.send_error(404)
                return
            self.send_response(200)
            self.send_header("Content-Length", str(len(data)))
            self.send_header("Content-Type", "application/octet-stream")
            self.send_header("ETag", '"local-fixture"')
            self.send_header("Last-Modified", "Mon, 01 Jan 2024 00:00:00 GMT")
            self.end_headers()
            if self.command != "HEAD":
                self.wfile.write(data)

        def do_PUT(self):
            request = urlsplit(self.path)
            if not request.path.startswith("/fixture-artifacts/"):
                self.send_error(403)
                return
            object_id = request.path.removeprefix("/fixture-artifacts/")
            try:
                data = read_s3_http_body(self.rfile, self.headers)
            except ValueError:
                self.send_error(400)
                return
            if self.headers.get("X-Amz-Content-Sha256", "").startswith("STREAMING-AWS4-HMAC-SHA256-PAYLOAD"):
                if not data and self.headers.get("X-Amz-Decoded-Content-Length") == "0":
                    data = b""
                else:
                    try:
                        data = decode_s3_aws_chunks(data)
                    except ValueError:
                        self.send_error(400)
                        return
            artifact_objects[object_id] = data
            self.send_response(200)
            self.send_header("ETag", '"local-artifact"')
            self.end_headers()

    server = ThreadingHTTPServer(("127.0.0.1", 0), Objects)
    threading.Thread(target=server.serve_forever, daemon=True).start()
    try:
        with tempfile.TemporaryDirectory(prefix="host-check-", dir="/var/lib/hsoj-judge/work") as temporary, ExitStack() as children:
            root = Path(temporary)
            os.chown(root, account.pw_uid, account.pw_gid)
            socket = root / "redis.sock"
            password = "local-fixture-password"
            digest = hashlib.sha256(password.encode()).hexdigest()
            acl = (PROJECT / "deploy/redis-users.acl.in").read_text()
            for key, value in dict(ADMIN_HASH=digest, API_HASH=digest, JUDGE_HASH=digest,
                                   JOBS="oj:judge:jobs", READY="oj:judge:jobs:ready", PAYLOADS="oj:judge:jobs:payloads",
                                   SEQUENCE="oj:judge:jobs:sequence", ADMITTED="oj:judge:jobs:admitted:*",
                                   RESULTS="oj:judge:results", DEAD="oj:judge:dead",
                                   IDEMPOTENCY="oj:idempotency:judge-result").items():
                acl = acl.replace("@" + key + "@", value)
            acl_path = root / "users.acl"
            acl_path.write_text(acl)
            os.chown(acl_path, account.pw_uid, account.pw_gid)
            clean = dict(PATH="/usr/bin:/bin", LANG="C.UTF-8", HOME="/nonexistent")

            def launch(argv, env, log):
                with (destination / log).open("wb") as handle:
                    process = subprocess.Popen(argv, env=env, cwd=release, stdout=handle, stderr=subprocess.STDOUT,
                                               user=account.pw_uid, group=account.pw_gid, extra_groups=[isolate_group])
                children.callback(stop_child, process)
                return process

            def redis(user, *args):
                output = subprocess.check_output(["redis-cli", "-s", str(socket), "--user", user, "--json", *args],
                                                 env=clean | {"REDISCLI_AUTH": password}, stderr=subprocess.DEVNULL, timeout=5)
                value = json.loads(output)
                if isinstance(value, dict) and "error" in value:
                    raise RuntimeError("Fixture Redis rejected a permitted operation")
                return value

            launch(["/usr/bin/redis-server", "--port", "0", "--unixsocket", str(socket), "--unixsocketperm", "700",
                    "--save", "", "--appendonly", "no", "--aclfile", str(acl_path)], clean, "redis.log")
            deadline = time.monotonic() + 5
            while not socket.exists():
                if time.monotonic() > deadline:
                    raise RuntimeError("Fixture Redis did not start")
                time.sleep(0.02)
            redis("hsoj-api", "XGROUP", "CREATE", "oj:judge:results", "backend-results", "0-0", "MKSTREAM")
            endpoint = "127.0.0.1:" + str(server.server_port)
            env = clean | {key: installed[key] for key in ("JUDGE_CPUS", "JUDGE_LANGUAGES", "JUDGE_TESTLIB_DIR")}
            env.update(JUDGE_LANGUAGES=str(release / "configs/languages/languages.json"), JUDGE_TESTLIB_DIR=str(release / "assets/testlib"), REDIS_URL="unix://hsoj-judge:" + password + "@" + str(socket),
                       JUDGE_S3_ENDPOINT=endpoint, JUDGE_S3_BUCKET="fixture", JUDGE_S3_USE_SSL="false",
                       JUDGE_S3_ACCESS_KEY="local-fixture-user", JUDGE_S3_SECRET_KEY="local-fixture-secret",
                       JUDGE_ARTIFACT_BUCKET="fixture-artifacts",
                       JUDGE_WORK_ROOT=str(root / "jobs"), JUDGE_COMPILE_CACHE=str(root / "cache"),
                       JUDGE_SANDBOX="isolate", JUDGE_ISOLATE="/usr/bin/isolate", JUDGE_ISOLATE_BOX_BASE="980",
                       JUDGE_CONSUMER="installed-worker-check", JUDGE_MAX_CONCURRENT_CASES="1")
            worker = launch([str(release / "bin/judge-worker")], env, "worker.log")
            cpp = '#include <iostream>\nint main(){long a,b;std::cin>>a>>b;std::cout<<a+b<<"\\n";}'
            checker_source = '''#include "testlib.h"
int main(int argc, char** argv) {
  registerTestlibCmd(argc, argv);
  if (!inf.seekEof()) {
    int a = inf.readInt(), b = inf.readInt();
    if (a + b != 42) quitf(_fail, "invalid input fixture");
  }
  if (!ans.seekEof() && ans.readInt() != 42) quitf(_fail, "invalid answer fixture");
  if (ouf.readInt() != 42) quitf(_wa, "different answer");
  quitf(_ok, "private files readable under umask 0077");
}'''
            interactor_source = '''#include "testlib.h"
#include <iostream>
int main(int argc, char** argv) {
  registerInteraction(argc, argv);
  std::cout << "PING" << std::endl;
  std::string reply;
  if (!std::getline(std::cin, reply) || reply != "PING") quitf(_wa, "unexpected reply");
  quitf(_ok, "private program directory accessible");
}'''
            cpp_echo = '#include <iostream>\nint main(){std::string s;std::getline(std::cin,s);std::cout<<s<<std::endl;}'
            fixtures = [
                ("cpp", "accepted", cpp),
                ("c", "accepted", '#include <stdio.h>\nint main(){long a,b;scanf("%ld%ld",&a,&b);printf("%ld\\n",a+b);}'),
                ("python", "accepted", "a,b=map(int,input().split()); print(a+b)"),
                ("python", "wrong_answer", "print(0)"),
                ("cpp", "compile_error", "this is not valid C++"),
                ("python", "time_limit", "while True: pass"),
                ("python", "output_limit_exceeded", "print('x'*20000)"),
                ("cpp", "accepted", cpp),  # Reuse the compiled artifact under umask 0077.
                ("python", "accepted", "a,b=map(int,input().split()); print(a+b)", "testlib"),
                ("python", "wrong_answer", "print(0)", "testlib"),
                ("python", "accepted", "a,b=map(int,open('input.in').read().split()); open('answer.out','w').write(str(a+b))", "testlib-file-io"),
                ("", "accepted", "42\n", "testlib-output-only"),
                ("python", "accepted", "print(42)", "testlib-empty"),
                ("cpp", "accepted", cpp_echo, "interactive"),
                ("python", "accepted", "import sys\nprint(sys.stdin.readline().strip(),flush=True)", "interactive"),
                ("python", "wrong_answer", "input();print('NO',flush=True)", "interactive"),
                ("cpp", "accepted", cpp_echo, "interactive-no-record"),
            ]
            # Every advertised selection must compile and run under its actual
            # toolchain. Java also verifies packaging of additional class files.
            matrix = []
            for version, standard in (("11", 201103), ("14", 201402), ("17", 201703), ("20", 202002), ("23", 202302)):
                source = '#include <cstdio>\nstatic_assert(__cplusplus == ' + str(standard) + 'L, "wrong language standard");\nint main(){puts("42");}'
                matrix.append(("cpp", "accepted", source, "default", version))
            for version in ("8", "11", "17", "21", "25"):
                actual_version = "1.8" if version == "8" else version
                source = 'class Helper { static int answer(){java.util.Scanner s=new java.util.Scanner(System.in);return s.nextInt()+s.nextInt();} }\npublic class Main { public static void main(String[] args) { if (!System.getProperty("java.specification.version").equals("' + actual_version + '")) throw new RuntimeException("wrong JVM"); System.out.println(Helper.answer()); } }'
                matrix.append(("java", "accepted", source, "default", version))
            matrix.extend([
                ("python", "accepted", "a,b=map(int,input().split()); print(a+b)", "ide-run-only"),
                ("python", "wrong_answer", "a,b=map(int,input().split()); print(a+b)", "ide-empty-answer"),
                ("pascal", "accepted", "program Main; var a,b:longint; begin readln(a,b); writeln(a+b); end.", "default", "fpc"),
                ("python", "accepted", "import sys; assert sys.version_info.major == 3; print(42)", "default", "3"),
                ("go", "accepted", 'package main\nimport ("fmt"; "os"; "syscall")\nfunc main(){f,e:=os.Create("lock"); if e!=nil {panic(e)}; if syscall.Flock(int(f.Fd()),syscall.LOCK_EX|syscall.LOCK_NB)!=syscall.ENOSYS {panic("runtime file locks enabled")}; var a,b int;fmt.Scan(&a,&b);fmt.Println(a+b)}', "default", ""),
                ("c", "accepted", '#include <stdio.h>\nint main(){puts("42");}', "default", ""),
                # Repeated Java source exercises the packaged artifact cache.
                matrix[-1],
                ("java", "accepted", 'public class Main { public static void main(String[] a){System.out.println(new java.util.Scanner(System.in).nextLine());} }', "interactive", "17"),
                ("go", "accepted", 'package main\nimport("fmt";"bufio";"os")\nfunc main(){s,_:=bufio.NewReader(os.Stdin).ReadString(10);fmt.Print(s)}', "interactive", ""),
                ("pascal", "accepted", 'program Main; var s:ansistring; begin readln(s); writeln(s); end.', "interactive", "fpc"),
                ("java", "compile_error", "this is invalid Java", "default", "17"),
                ("go", "compile_error", "this is invalid Go", "default", ""),
                ("pascal", "compile_error", "this is invalid Pascal", "default", "fpc"),
                ("java", "time_limit", "public class Main { public static void main(String[] a){ while(true){} } }", "default", "17"),
                ("go", "time_limit", "package main\nfunc main(){for{}}", "default", ""),
            ])
            fixtures.extend(matrix)
            for index, fixture in enumerate(fixtures):
                language, verdict, source = fixture[:3]
                mode = fixture[3] if len(fixture) >= 4 else "default"
                version = fixture[4] if len(fixture) >= 5 else ""
                files = []
                ide_fixture = mode in ("ide-run-only", "ide-empty-answer")
                input_text = "1 2\n" if ide_fixture else "" if mode == "testlib-empty" else "19 23\n"
                answer_text = "" if mode in ("testlib-empty", "ide-empty-answer") else "42\n"
                for kind, content in (("source", source), ("input", input_text), ("answer", answer_text)):
                    key, data = str(uuid.uuid4()), content.encode()
                    objects[key] = data
                    files.append(dict(id=key, object_key=key, kind=kind, bytes=len(data), sha256=hashlib.sha256(data).hexdigest()))
                identity = str(uuid.uuid4())
                expected[identity] = verdict
                modes[identity] = mode
                expected_label = language + ("/" + version if version else "")
                print("queued", identity, expected_label, verdict, flush=True)
                job = dict(job_id=identity, run_id=str(uuid.uuid4()), submission_id=str(uuid.uuid4()),
                           problem_id=str(uuid.uuid4()), attempt=1, problem_type="traditional",
                           language=language, language_version=version,
                           storage=dict(kind="minio", endpoint=endpoint, bucket="fixture"), files=files,
                           sources=[dict(role="main", file_id=files[0]["id"])],
                           tests=[dict(case_id="sum", input=files[1]["id"], answer=files[2]["id"])],
                           limits=dict(cpu_ms=200, wall_ms=1000, memory_bytes=128 << 20, output_bytes=4096, processes=1), config={})
                if mode == "ide-run-only":
                    job["run_only"] = True
                    job["tests"][0].pop("answer")
                if mode.startswith("testlib"):
                    key, data = str(uuid.uuid4()), checker_source.encode()
                    objects[key] = data
                    files.append(dict(id=key, object_key=key, kind="checker", bytes=len(data), sha256=hashlib.sha256(data).hexdigest()))
                    job["config"]["checker"] = dict(kind="testlib", source=dict(file_id=key))
                if mode == "testlib-file-io":
                    job["config"]["file_io"] = dict(input="input.in", output="answer.out")
                if mode == "testlib-output-only":
                    job.update(problem_type="output_only", sources=[])
                    job["tests"][0]["submission"] = files[0]["id"]
                if mode.startswith("interactive"):
                    key, data = str(uuid.uuid4()), interactor_source.encode()
                    objects[key] = data
                    files.append(dict(id=key, object_key=key, kind="interactor", bytes=len(data), sha256=hashlib.sha256(data).hexdigest()))
                    job.update(problem_type="interactive")
                    job["config"]["interactor"] = dict(file_id=key)
                    job["tests"][0]["record_interaction"] = mode != "interactive-no-record"
                redis("hsoj-api", "HSET", "oj:judge:jobs:payloads", identity, json.dumps(job))
                redis("hsoj-api", "ZADD", "oj:judge:jobs:ready", str(index), identity)
            deadline = time.monotonic() + 300
            while len(results) != len(expected):
                if worker.poll() is not None:
                    raise RuntimeError("Installed fixture worker stopped; see private verification logs")
                for _, fields in redis("hsoj-admin", "XRANGE", "oj:judge:results", "-", "+"):
                    envelope = dict(zip(fields[::2], fields[1::2]))
                    if set(envelope) != {"message_type", "payload"}:
                        raise RuntimeError("Unexpected judge stream fields")
                    if envelope["message_type"] != "judge.job_result":
                        continue
                    item = json.loads(envelope["payload"])
                    results[item["job_id"]] = item
                if time.monotonic() > deadline:
                    raise RuntimeError("Timed out waiting for fixture results")
                time.sleep(0.05)
            deadline = time.monotonic() + 5
            while redis("hsoj-admin", "XPENDING", "oj:judge:jobs", "judge-workers")[0] != 0:
                if time.monotonic() > deadline:
                    raise RuntimeError("Fixture jobs were not acknowledged")
                time.sleep(0.05)
            for identity, verdict in expected.items():
                actual = results[identity]["verdict"]
                print(identity, actual, flush=True)
                if actual != verdict:
                    raise RuntimeError("Unexpected fixture verdict: " + identity + " expected=" + verdict + " actual=" + actual)
                item = results[identity]
                for case in item["case_results"] or []:
                    for kind in ("output", "feed", "stage_a_output", "stderr", "checker_output"):
                        if kind in case or kind + "_file" in case:
                            raise RuntimeError("Unexpected full output in terminal result: " + kind)
                        sample = case.get(kind + "_preview")
                        if sample is not None and (len(sample["preview"].encode()) > 1024 or sample["bytes"] < 0):
                            raise RuntimeError("Malformed case preview: " + kind)
                if "compile_error" in item:
                    raise RuntimeError("Terminal result embedded inline compiler diagnostics")
                if verdict == "compile_error":
                    ref = item.get("compile_file")
                    if not ref or artifact_objects.get(ref["id"]) is None:
                        raise RuntimeError("Compiler artifact reference was not stored")
                    data = artifact_objects[ref["id"]]
                    if len(data) != ref["bytes"] or hashlib.sha256(data).hexdigest() != ref["sha256"]:
                        raise RuntimeError("Compiler artifact metadata did not match its stored bytes")
                mode = modes[identity]
                if mode == "ide-run-only":
                    if item["case_results"][0].get("output_preview") != {"preview": "3\n", "bytes": 2}:
                        raise RuntimeError("Missing run-only output preview")
                if mode.startswith("interactive"):
                    case = item["case_results"][0]
                    for name in ("output_preview", "feed_preview"):
                        if mode == "interactive-no-record":
                            if name in case:
                                raise RuntimeError("Disabled interaction recording retained content")
                        elif verdict == "accepted" and case.get(name) != {"preview": "PING\n", "bytes": 5}:
                            raise RuntimeError("Missing interaction preview: " + name)
            print("Installed worker: " + str(len(fixtures)) + " real-isolate verdicts, role-limited Redis delivery and job acknowledgement verified")
    finally:
        server.shutdown()
        server.server_close()
        (destination / "results.json").write_text(json.dumps(dict(expected=expected, results=results), indent=2) + "\n")
        print("Private verification record:", destination)


if __name__ == "__main__":
    import argparse
    parser = argparse.ArgumentParser()
    parser.add_argument("--release", default="/opt/hsoj-judge/current", help="Candidate or installed release with binary, language config and testlib")
    verify(parser.parse_args().release)
