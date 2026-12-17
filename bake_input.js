'use strict';

const crypto = require('node:crypto');
const fs = require('node:fs');
const { Readable } = require('node:stream');
const { pipeline } = require('node:stream/promises');

const metadataRoot = 'http://169.254.169.254/computeMetadata/v1/instance/';

async function metadata(path, missingAllowed = false) {
  const response = await fetch(metadataRoot + path, {
    headers: { 'Metadata-Flavor': 'Google' }, redirect: 'error',
    signal: AbortSignal.timeout(5000),
  });
  if (missingAllowed && response.status === 404) return '';
  if (!response.ok || response.headers.get('Metadata-Flavor') !== 'Google') throw Error();
  const bytes = await response.arrayBuffer();
  if (bytes.byteLength > 49152) throw Error();
  return Buffer.from(bytes).toString();
}

async function run() {
  const [challenge, callerKey, manifest, bucket, objects] = JSON.parse(process.argv[2]);
  const { publicKey, privateKey } = crypto.generateKeyPairSync('x25519');
  const identity = await metadata('id');
  if (!/^[1-9][0-9]{0,19}$/.test(identity)) throw Error();
  const nonce = crypto.randomBytes(16).toString('hex');
  const publicValue = publicKey.export({ format: 'jwk' }).x;
  const serial = fs.existsSync('/dev/ttyAMA0') ? '/dev/ttyAMA0' : '/dev/ttyS0';
  fs.writeFileSync(serial, `PULSE_GCE_BAKE_KEY_V1 ${challenge} ${nonce} ${publicValue}\n`, { flag: 'a' });
  const caller = crypto.createPublicKey({ key: { kty: 'OKP', crv: 'X25519', x: callerKey }, format: 'jwk' });
  const secret = crypto.diffieHellman({ privateKey, publicKey: caller });
  const key = crypto.hkdfSync('sha256', secret, Buffer.alloc(0), 'pulse-gce-prepare-v1', 32);
  for (let tries = 0; tries < 120; tries++) {
    const record = await metadata('attributes/pulse-bake-input', true);
    if (!record) {
      await new Promise(resolve => setTimeout(resolve, 1000));
      continue;
    }
    const wire = Buffer.from(record, 'base64url');
    const decipher = crypto.createDecipheriv('aes-256-gcm', key, wire.subarray(0, 12));
    decipher.setAAD(Buffer.from(`bake:${challenge}:${identity}:${nonce}:${manifest}`));
    decipher.setAuthTag(wire.subarray(-16));
    const scoped = JSON.parse(Buffer.concat([decipher.update(wire.subarray(12, -16)), decipher.final()]));
    if (scoped.Expires <= Date.now() / 1000 || typeof scoped.Token !== 'string' || !scoped.Token) throw Error();
    for (const [index, object] of objects.entries()) {
      const target = new URL(`https://storage.googleapis.com/storage/v1/b/${bucket}/o/${encodeURIComponent(object.Name)}`);
      target.search = new URLSearchParams({ alt: 'media', generation: object.Generation, ifGenerationMatch: object.Generation });
      const response = await fetch(target, {
        headers: { Authorization: `Bearer ${scoped.Token}` }, redirect: 'error',
        signal: AbortSignal.timeout(300000),
      });
      if (!response.ok || !response.body) throw Error();
      await pipeline(Readable.fromWeb(response.body), fs.createWriteStream(index === 0 ? 'c2j' : 'guest', { flags: 'wx', mode: 0o600 }));
    }
    return;
  }
  throw Error();
}

run().catch(() => { process.stderr.write('Scoped build input could not be retrieved\n'); process.exitCode = 1; });
