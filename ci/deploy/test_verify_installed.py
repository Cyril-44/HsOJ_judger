"""Unit tests for the installed-worker HTTP fixture's S3 request decoding."""
import importlib.util
import io
from pathlib import Path
import unittest

path = Path(__file__).resolve().with_name("verify_installed.py")
spec = importlib.util.spec_from_file_location("verify_installed", path)
verify_installed = importlib.util.module_from_spec(spec)
spec.loader.exec_module(verify_installed)


def aws_chunk(data):
    return (f"{len(data):x};chunk-signature=" + "a" * 64 + "\r\n").encode() + data + b"\r\n"


def http_chunks(data):
    return f"{len(data):x}\r\n".encode() + data + b"\r\n0\r\n\r\n"


class S3RequestBody(unittest.TestCase):
    def test_decodes_zero_length_aws_signed_body_inside_http_chunked_transfer(self):
        aws_body = b"0;chunk-signature=" + b"a" * 64 + b"\r\n\r\n"
        wire = http_chunks(aws_body)
        request_body = verify_installed.read_s3_http_body(io.BytesIO(wire), {"Transfer-Encoding": "chunked"})
        self.assertEqual(request_body, aws_body)
        self.assertEqual(verify_installed.decode_s3_aws_chunks(request_body), b"")

    def test_decodes_nonempty_signed_body_byte_exactly(self):
        aws_body = aws_chunk(b"artifact bytes") + b"0;chunk-signature=" + b"b" * 64 + b"\r\n\r\n"
        wire = http_chunks(aws_body)
        request_body = verify_installed.read_s3_http_body(io.BytesIO(wire), {"Transfer-Encoding": "chunked"})
        self.assertEqual(verify_installed.decode_s3_aws_chunks(request_body), b"artifact bytes")

    def test_accepts_zero_length_stream_when_http_reports_no_payload_body(self):
        self.assertEqual(verify_installed.read_s3_http_body(io.BytesIO(b""), {"Content-Length": "0"}), b"")


if __name__ == "__main__":
    unittest.main()
