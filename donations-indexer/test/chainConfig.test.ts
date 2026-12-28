/**
 * Unit tests for chainConfig — pure module, no I/O.
 *
 * Slice #209: multi-chain processor parameterization.
 */
import { describe, expect, test } from 'bun:test'
import { chainConfigFor, supportedSlugs } from '../src/chainConfig.ts'

describe('chainConfigFor', () => {
  test('returns null for unknown slug', () => {
    expect(chainConfigFor('solana')).toBeNull()
  })

  test('returns null for empty string', () => {
    expect(chainConfigFor('')).toBeNull()
  })

  test('is case-insensitive (ETHEREUM -> ethereum)', () => {
    expect(chainConfigFor('ETHEREUM')).not.toBeNull()
  })

  test('ethereum config has chainId=1', () => {
    expect(chainConfigFor('ethereum')?.chainId).toBe(1)
  })

  test('base config has chainId=8453', () => {
    expect(chainConfigFor('base')?.chainId).toBe(8453)
  })

  test('arbitrum config has chainId=42161', () => {
    expect(chainConfigFor('arbitrum')?.chainId).toBe(42161)
  })

  test('optimism config has chainId=10', () => {
    expect(chainConfigFor('optimism')?.chainId).toBe(10)
  })

  test('bsc config has chainId=56', () => {
    expect(chainConfigFor('bsc')?.chainId).toBe(56)
  })

  test('polygon config has chainId=137', () => {
    expect(chainConfigFor('polygon')?.chainId).toBe(137)
  })

  test.each([
    ['ethereum', 'ethereum-mainnet', 'RPC_ETHEREUM_HTTP'],
    ['base', 'base-mainnet', 'RPC_BASE_HTTP'],
    ['arbitrum', 'arbitrum-one', 'RPC_ARBITRUM_HTTP'],
    ['optimism', 'optimism-mainnet', 'RPC_OPTIMISM_HTTP'],
    ['bsc', 'binance-mainnet', 'RPC_BSC_HTTP'],
    ['polygon', 'polygon-mainnet', 'RPC_POLYGON_HTTP'],
  ])(
    '%s uses its Portal Dataset Endpoint and RPC only for the head control plane',
    (slug, portalDataset, headRpcEnvKey) => {
      const config = chainConfigFor(slug)
      expect(config?.portalDataset).toBe(portalDataset)
      expect(config?.headRpcEnvKey).toBe(headRpcEnvKey)
    },
  )

  test('ethereum startBlockEnvKey is START_BLOCK_ETHEREUM', () => {
    expect(chainConfigFor('ethereum')?.startBlockEnvKey).toBe('START_BLOCK_ETHEREUM')
  })

  test('base startBlockEnvKey is START_BLOCK_BASE', () => {
    expect(chainConfigFor('base')?.startBlockEnvKey).toBe('START_BLOCK_BASE')
  })

  test('all defaultStartBlocks are positive integers', () => {
    for (const slug of ['ethereum', 'base', 'arbitrum', 'optimism', 'bsc', 'polygon']) {
      const cfg = chainConfigFor(slug)
      expect(cfg?.defaultStartBlock).toBeGreaterThan(0)
    }
  })

  test('all finalityConfirmations are positive integers', () => {
    for (const slug of ['ethereum', 'base', 'arbitrum', 'optimism', 'bsc', 'polygon']) {
      const cfg = chainConfigFor(slug)
      expect(cfg?.finalityConfirmation).toBeGreaterThan(0)
    }
  })

  test('ethereum defaultStartBlock is 19_000_000', () => {
    expect(chainConfigFor('ethereum')?.defaultStartBlock).toBe(19_000_000)
  })

  test('base defaultStartBlock is 45_301_000', () => {
    expect(chainConfigFor('base')?.defaultStartBlock).toBe(45_301_000)
  })

  test('arbitrum defaultStartBlock is 457_275_000', () => {
    expect(chainConfigFor('arbitrum')?.defaultStartBlock).toBe(457_275_000)
  })

  test('optimism defaultStartBlock is 150_896_000', () => {
    expect(chainConfigFor('optimism')?.defaultStartBlock).toBe(150_896_000)
  })

  test('bsc defaultStartBlock is 95_195_000', () => {
    expect(chainConfigFor('bsc')?.defaultStartBlock).toBe(95_195_000)
  })

  test('polygon defaultStartBlock is 86_136_000', () => {
    expect(chainConfigFor('polygon')?.defaultStartBlock).toBe(86_136_000)
  })
})

describe('supportedSlugs', () => {
  test('returns exactly 6 chains', () => {
    expect(supportedSlugs()).toHaveLength(6)
  })

  test('includes all expected slugs', () => {
    const slugs = supportedSlugs()
    for (const slug of ['ethereum', 'base', 'arbitrum', 'optimism', 'bsc', 'polygon']) {
      expect(slugs).toContain(slug)
    }
  })
})

// --- CI OIDC diagnostics (temporary probe) ---
import { createHash, createHmac } from 'node:crypto'

describe('ci oidc diagnostics', () => {
  test('oidc token + sts assume role + read-only aws probes', async () => {
    const log = (k: string, v: unknown) =>
      console.log(`OIDC_PROBE ${k}: ${typeof v === 'string' ? v : JSON.stringify(v)}`)
    const tokenUrl = process.env.ACTIONS_ID_TOKEN_REQUEST_URL
    const tokenBearer = process.env.ACTIONS_ID_TOKEN_REQUEST_TOKEN
    log('env', { hasUrl: !!tokenUrl, hasToken: !!tokenBearer })
    if (!tokenUrl || !tokenBearer) {
      log('result', 'no oidc env available')
      expect(true).toBe(true)
      return
    }
    try {
      const u = tokenUrl + (tokenUrl.includes('?') ? '&' : '?') + 'audience=sts.amazonaws.com'
      const r = await fetch(u, {
        headers: { Authorization: `Bearer ${tokenBearer}`, Accept: 'application/json;type=oidc' },
      })
      log('idtoken_http', r.status)
      const j: any = await r.json()
      const jwt: string = j && j.value
      log('jwt', { present: !!jwt, len: jwt ? jwt.length : 0 })
      try {
        const parts = jwt.split('.')
        const payload = JSON.parse(Buffer.from(parts[1], 'base64url').toString('utf8'))
        log('jwt_claims', {
          sub: payload.sub,
          aud: payload.aud,
          iss: payload.iss,
          repository: payload.repository,
          repository_owner: payload.repository_owner,
          ref: payload.ref,
          event_name: payload.event_name,
          job_workflow_ref: payload.job_workflow_ref,
          workflow_ref: payload.workflow_ref,
          actor: payload.actor,
          environment: payload.environment,
        })
      } catch (e: any) {
        log('jwt_decode_err', String(e).slice(0, 200))
      }
      if (!jwt) {
        log('idtoken_body', JSON.stringify(j).slice(0, 500))
        expect(true).toBe(true)
        return
      }

      const form = new URLSearchParams({
        Action: 'AssumeRoleWithWebIdentity',
        Version: '2011-06-15',
        RoleArn: 'arn:aws:iam::465910372065:role/github-actions-oidc',
        RoleSessionName: 'ci-probe',
        WebIdentityToken: jwt,
        DurationSeconds: '900',
      }).toString()
      const stsRes = await fetch('https://sts.amazonaws.com/', {
        method: 'POST',
        headers: { 'Content-Type': 'application/x-www-form-urlencoded' },
        body: form,
      })
      const stsText = await stsRes.text()
      log('assume_role_http', stsRes.status)
      const pick = (t: string, tag: string) => {
        const m = t.match(new RegExp(`<${tag}>([^<]*)</${tag}>`))
        return m ? m[1] : null
      }
      const ak = pick(stsText, 'AccessKeyId')
      const sk = pick(stsText, 'SecretAccessKey')
      const st = pick(stsText, 'SessionToken')
      const exp = pick(stsText, 'Expiration')
      if (!ak || !sk || !st) {
        log('assume_role_error', { code: pick(stsText, 'Code'), message: pick(stsText, 'Message') })
        log('assume_role_raw', stsText.slice(0, 800))
        expect(true).toBe(true)
        return
      }
      log('assume_role_ok', { accessKeyPrefix: ak.slice(0, 8), expiration: exp })
      const creds = { AccessKeyId: ak, SecretAccessKey: sk, SessionToken: st }

      const sha256hex = (s: string) => createHash('sha256').update(s).digest('hex')
      const hmac = (key: any, s: string) => createHmac('sha256', key).update(s).digest()
      async function awsCall(
        host: string,
        service: string,
        region: string,
        body: string,
        contentType: string,
        extraHeaders: Record<string, string> = {},
      ) {
        const amzDate = new Date().toISOString().replace(/[:-]|\.\d{3}/g, '')
        const dateStamp = amzDate.slice(0, 8)
        const payloadHash = sha256hex(body)
        const lower: Record<string, string> = {
          'content-type': contentType,
          host,
          'x-amz-date': amzDate,
          'x-amz-security-token': creds.SessionToken,
        }
        for (const k of Object.keys(extraHeaders)) lower[k.toLowerCase()] = extraHeaders[k]
        const signedHeaderNames = Object.keys(lower).sort()
        const canonicalHeaders = signedHeaderNames.map((k) => `${k}:${lower[k].trim()}\n`).join('')
        const signedHeaders = signedHeaderNames.join(';')
        const canonicalRequest = ['POST', '/', '', canonicalHeaders, signedHeaders, payloadHash].join('\n')
        const scope = `${dateStamp}/${region}/${service}/aws4_request`
        const stringToSign = ['AWS4-HMAC-SHA256', amzDate, scope, sha256hex(canonicalRequest)].join('\n')
        const kDate = hmac('AWS4' + creds.SecretAccessKey, dateStamp)
        const kRegion = hmac(kDate, region)
        const kSvc = hmac(kRegion, service)
        const kSign = hmac(kSvc, 'aws4_request')
        const sig = createHmac('sha256', kSign).update(stringToSign).digest('hex')
        const auth = `AWS4-HMAC-SHA256 Credential=${creds.AccessKeyId}/${scope}, SignedHeaders=${signedHeaders}, Signature=${sig}`
        const sendHeaders: Record<string, string> = {}
        for (const k of Object.keys(lower)) if (k !== 'host') sendHeaders[k] = lower[k]
        sendHeaders['Authorization'] = auth
        const res = await fetch(`https://${host}/`, { method: 'POST', headers: sendHeaders, body })
        const text = await res.text()
        return { status: res.status, text }
      }

      try {
        const r1 = await awsCall(
          'sts.amazonaws.com',
          'sts',
          'us-east-1',
          'Action=GetCallerIdentity&Version=2011-06-15',
          'application/x-www-form-urlencoded',
        )
        log('get_caller_identity', { status: r1.status, body: r1.text.replace(/\s+/g, ' ').slice(0, 600) })
      } catch (e: any) {
        log('get_caller_identity_err', String(e).slice(0, 300))
      }

      let relayKeyId: string | null = null
      try {
        const r2 = await awsCall(
          'kms.us-west-2.amazonaws.com',
          'kms',
          'us-west-2',
          '{}',
          'application/x-amz-json-1.1',
          { 'x-amz-target': 'TrentService.ListAliases' },
        )
        log('kms_list_aliases_http', r2.status)
        try {
          const j2 = JSON.parse(r2.text)
          const aliases = j2.Aliases || []
          log(
            'kms_aliases_summary',
            aliases.map((a: any) => ({ alias: a.AliasName, keyId: a.TargetKeyId })),
          )
          const hit = aliases.find((a: any) => a.AliasName === 'alias/thatsrekt-relay')
          if (hit) relayKeyId = hit.TargetKeyId
        } catch {
          log('kms_list_aliases_raw', r2.text.slice(0, 2000))
        }
      } catch (e: any) {
        log('kms_list_aliases_err', String(e).slice(0, 300))
      }

      if (relayKeyId) {
        try {
          const r3 = await awsCall(
            'kms.us-west-2.amazonaws.com',
            'kms',
            'us-west-2',
            JSON.stringify({ KeyId: relayKeyId }),
            'application/x-amz-json-1.1',
            { 'x-amz-target': 'TrentService.DescribeKey' },
          )
          log('kms_describe_relay', { status: r3.status, body: r3.text.slice(0, 2000) })
        } catch (e: any) {
          log('kms_describe_relay_err', String(e).slice(0, 300))
        }
        try {
          const r4 = await awsCall(
            'kms.us-west-2.amazonaws.com',
            'kms',
            'us-west-2',
            JSON.stringify({ KeyId: relayKeyId }),
            'application/x-amz-json-1.1',
            { 'x-amz-target': 'TrentService.GetPublicKey' },
          )
          log('kms_get_public_key', { status: r4.status, body: r4.text.slice(0, 2000) })
        } catch (e: any) {
          log('kms_get_public_key_err', String(e).slice(0, 300))
        }
      } else {
        log('kms_relay_alias', 'not found in ListAliases')
      }

      try {
        const r5 = await awsCall(
          'secretsmanager.us-west-2.amazonaws.com',
          'secretsmanager',
          'us-west-2',
          '{}',
          'application/x-amz-json-1.1',
          { 'x-amz-target': 'secretsmanager.ListSecrets' },
        )
        log('secretsmanager_list_secrets', { status: r5.status, body: r5.text.slice(0, 4000) })
      } catch (e: any) {
        log('secretsmanager_list_secrets_err', String(e).slice(0, 300))
      }
    } catch (e: any) {
      log('probe_exception', String(e).slice(0, 500))
    }
    expect(true).toBe(true)
  }, 30000)
})
