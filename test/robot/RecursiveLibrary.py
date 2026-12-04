"""Exercise public recursion, real registry plans and scheduling over HTTP."""
import json
from pathlib import Path
import subprocess
import tempfile
import threading
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer
from urllib.parse import parse_qs, urlsplit


class RecursiveLibrary:
    ROBOT_LIBRARY_SCOPE = "SUITE"

    def build_recursive_runner(self):
        self.repo = Path(__file__).resolve().parents[2]
        self.temp = tempfile.TemporaryDirectory(prefix="omni-recursive-")
        self.binary = str(Path(self.temp.name) / "recursive")
        subprocess.run(
            ["go", "build", "-o", self.binary, "./test/robot/testdata/recursive"],
            cwd=self.repo, check=True, timeout=120,
        )

    def clean_recursive_runner(self):
        self.temp.cleanup()

    def recursive_folders(self, mode):
        events = []
        lock = threading.Lock()
        partitions = threading.Barrier(2)
        independent = threading.Event()

        class Handler(BaseHTTPRequestHandler):
            def log_message(self, *_):
                pass

            def do_GET(self):
                parent = parse_qs(urlsplit(self.path).query)["parent"][0]
                with lock:
                    events.append(f"start {parent}")
                if parent == "independent":
                    independent.set()
                if parent in ("a", "b"):
                    try:
                        partitions.wait(timeout=5)
                    except threading.BrokenBarrierError:
                        self.send_error(500, "recursive partitions did not overlap")
                        return
                    if mode == "overlap" and not independent.wait(timeout=5):
                        self.send_error(500, "independent work did not start during recursion")
                        return
                children = {"root": ["a", "b"], "a": ["c"], "b": ["c"], "c": ["a"], "independent": ["outside"]}
                data = json.dumps([{"id": value} for value in children[parent]]).encode()
                with lock:
                    events.append(f"finish {parent}")
                self.send_response(200)
                self.send_header("Content-Type", "application/json")
                self.send_header("Content-Length", str(len(data)))
                self.end_headers()
                self.wfile.write(data)

        with ThreadingHTTPServer(("127.0.0.1", 0), Handler) as server:
            worker = threading.Thread(target=server.serve_forever, daemon=True)
            worker.start()
            try:
                result = subprocess.run(
                    [self.binary, str(self.repo / "pkg/omnisdk/testdata/authreg"),
                     f"http://127.0.0.1:{server.server_port}", mode],
                    capture_output=True, text=True, timeout=15,
                )
            finally:
                server.shutdown()
                worker.join()
        assert result.returncode == 0, (result.stderr, events)
        assert sorted(json.loads(line)["id"] for line in result.stdout.splitlines()) == ["a", "b", "c", "outside"]
        assert events.count("start c") == 1, events
        if mode == "strict":
            assert events.index("finish c") < events.index("start independent"), events
        else:
            assert events.index("start independent") < events.index("finish a"), events
