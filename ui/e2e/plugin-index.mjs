// The plugin catalog the server under test reads, in place of the one on
// GitHub: a test must not fail because the network did.
import { createServer } from 'node:http'

const plugins = [
  {
    name: 'example-hello',
    version: '0.1.0',
    description: 'A hello-world source',
    archive_url: 'http://127.0.0.1/example-hello-0.1.0.bkg',
    sha256: '0'.repeat(64),
  },
]

createServer((_, res) => {
  res.setHeader('Content-Type', 'application/json')
  res.end(JSON.stringify({ version: 1, plugins }))
}).listen(Number(process.argv[2]), '127.0.0.1')
