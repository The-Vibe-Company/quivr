"""Owner test of the loopback query encoder's `encoding_format` wire.

Run from the repository root: python3 -m unittest deploy.cpu.text_encoder_test
"""
import base64
import http.client
import json
import queue
import socket
import struct
import threading
import unittest
from unittest.mock import patch

from deploy.cpu import embedding_server, text_encoder


# float32 values a decimal round trip could disturb, padded to the model width.
VECTOR = [0.1, -0.33333334, 1e-8, 3.1415927, -2.5e12, 0.7071068] + [0.0] * (text_encoder.DIMENSIONS - 6)
FLOAT32 = list(struct.unpack(f'<{text_encoder.DIMENSIONS}f', struct.pack(f'<{text_encoder.DIMENSIONS}f', *VECTOR)))


class _Rows:
    def __init__(self, rows):
        self._rows = rows
        self.shape = (len(rows), text_encoder.DIMENSIONS)

    def tolist(self):
        return self._rows


class _Model:
    def encode(self, texts, **_kwargs):
        return _Rows([FLOAT32[:] for _ in texts])


class EncodingFormatTest(unittest.TestCase):
    def setUp(self):
        self.server = text_encoder.create_server(_Model(), port=0)
        self.thread = threading.Thread(target=self.server.serve_forever, daemon=True)
        self.thread.start()

    def tearDown(self):
        self.server.shutdown()
        self.server.server_close()
        self.thread.join(2)

    def embed(self, **fields):
        body = {'model': text_encoder.MODEL, 'input': ['task: search result | query: harbor'], **fields}
        connection = http.client.HTTPConnection('127.0.0.1', self.server.server_port, timeout=2)
        try:
            connection.request('POST', '/v1/embeddings', body=json.dumps(body).encode(),
                               headers={'Content-Type': 'application/json'})
            response = connection.getresponse()
            return response.status, json.loads(response.read())
        finally:
            connection.close()

    def test_base64_answers_the_packed_float32_of_the_float_answer(self):
        status, floats = self.embed()
        self.assertEqual(status, 200)
        self.assertEqual(floats['data'][0]['embedding'], FLOAT32)
        status, explicit = self.embed(encoding_format='float')
        self.assertEqual((status, explicit), (200, floats))

        status, packed = self.embed(encoding_format='base64')
        self.assertEqual(status, 200)
        embedding = packed['data'][0]['embedding']
        self.assertIsInstance(embedding, str)
        raw = base64.b64decode(embedding, validate=True)
        self.assertEqual(len(raw), 4 * text_encoder.DIMENSIONS)
        self.assertEqual(list(struct.unpack(f'<{text_encoder.DIMENSIONS}f', raw)), FLOAT32)

    def test_unknown_encoding_format_is_refused(self):
        for value in ('binary', 1, None):
            status, body = self.embed(encoding_format=value)
            self.assertEqual(status, 400, value)
            self.assertEqual(body['error']['code'], 'invalid_request')


class SocketPolicyTest(unittest.TestCase):
    def test_only_the_query_encoder_disables_nagle(self):
        observed = queue.Queue()

        def inspect_socket(handler):
            observed.put(handler.connection.getsockopt(socket.IPPROTO_TCP, socket.TCP_NODELAY))

        with patch.object(text_encoder.EncoderHandler, 'handle', inspect_socket), \
                text_encoder.create_server(_Model(), port=0) as query_server, \
                embedding_server.create_server(_Model(), 'test-token', host='127.0.0.1', port=0) as network_server:
            for server, expected in ((query_server, 1), (network_server, 0)):
                with self.subTest(server=server.RequestHandlerClass.__name__):
                    worker = threading.Thread(target=server.handle_request, daemon=True)
                    worker.start()
                    with socket.create_connection(server.server_address, timeout=2):
                        self.assertEqual(observed.get(timeout=2), expected)
                    worker.join(2)


if __name__ == '__main__':
    unittest.main()
