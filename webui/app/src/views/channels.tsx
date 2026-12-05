// SPDX-License-Identifier: AGPL-3.0-or-later

import { useEffect, useRef, useState } from 'preact/hooks'
import { api } from '../api/client'
import { toast } from '../components/toast'
import { locale } from '../i18n'

interface BindingRow {
  binding_id: string
  platform: string
  external_user_id: string
  external_chat_id: string
  display_name: string
  paired_at: number
}

interface LiveDriver {
  platform: string
  connected: boolean
  last_error?: string
}

interface QRModalState {
  platform: 'weixin' | 'feishu'
  sessionId: string
  qrSvg: string
  qrUrl: string
  status: string // wait | scaned | confirmed | expired
}

interface TelegramConnectedState {
  username: string
  deepLink: string
  qrSvg: string
  pairCode: string
}

/** Ultra-simple Mobile Control view:
 *  - WeChat: 1-click official iLink QR scan (0 fields, auto-paired)
 *  - Feishu: 1-click official QR bot registration (0 fields, manual fallback)
 *  - Telegram: paste BotToken -> scannable Deep-Link Start QR (zero typing)
 *  - QQ Bot: link to QQ OpenClaw quick-create -> 1-line AppID:AppSecret paste
 *  - Advanced/Enterprise (WeCom, DingTalk, manual Feishu) collapsed below. */
export function ChannelsSection() {
  const zh = locale() === 'zh-CN'
  const [loading, setLoading] = useState(true)
  const [error, setError] = useState('')
  const [platforms, setPlatforms] = useState<string[]>([])
  const [live, setLive] = useState<LiveDriver[]>([])
  const [bindings, setBindings] = useState<BindingRow[]>([])

  // Active QR scan flow (WeChat / Feishu)
  const [qrLoading, setQrLoading] = useState<'' | 'weixin' | 'feishu'>('')
  const [qrState, setQrState] = useState<QRModalState | null>(null)
  const pollTimer = useRef<number | null>(null)

  // Telegram quick connect
  const [tgToken, setTgToken] = useState('')
  const [tgBusy, setTgBusy] = useState(false)
  const [tgConnected, setTgConnected] = useState<TelegramConnectedState | null>(null)

  // QQ quick connect
  const [qqToken, setQqToken] = useState('')
  const [qqBusy, setQqBusy] = useState(false)
  const [qqPairCode, setQqPairCode] = useState('')

  // Collapsible advanced / manual fallback
  const [showAdvanced, setShowAdvanced] = useState(false)
  const [fsAppId, setFsAppId] = useState('')
  const [fsSecret, setFsSecret] = useState('')
  const [fsDomain, setFsDomain] = useState('feishu')
  const [dtClientId, setDtClientId] = useState('')
  const [dtSecret, setDtSecret] = useState('')
  const [savingAdv, setSavingAdv] = useState(false)

  function stopPolling() {
    if (pollTimer.current !== null) {
      window.clearInterval(pollTimer.current)
      pollTimer.current = null
    }
  }

  async function load() {
    setError('')
    try {
      const res = await api.getChannels()
      setPlatforms(res.platforms ?? [])
      setLive(res.live ?? [])
      setBindings(res.bindings ?? [])
      if (res.config) {
        setFsAppId(res.config.feishu?.app_id || '')
        setFsDomain(res.config.feishu?.domain || 'feishu')
        setDtClientId(res.config.dingtalk?.client_id || '')
      }
    } catch (e: unknown) {
      setError(e instanceof Error ? e.message : String(e))
    } finally {
      setLoading(false)
    }
  }

  useEffect(() => {
    void load()
    return () => stopPolling()
  }, [])

  function isEnabled(p: string): boolean {
    return platforms.includes(p)
  }

  function liveOf(p: string): LiveDriver | undefined {
    return live.find((x) => x.platform === p)
  }

  async function startQR(platform: 'weixin' | 'feishu', domain = 'feishu') {
    stopPolling()
    setQrLoading(platform)
    setError('')
    try {
      const res = await api.startChannelQR(platform, domain)
      setQrState({
        platform,
        sessionId: res.session_id,
        qrSvg: res.qr_svg,
        qrUrl: res.qr_url,
        status: 'wait',
      })
      const ms = Math.max(2000, (res.interval ?? 2) * 1000)
      pollTimer.current = window.setInterval(async () => {
        try {
          const st = await api.pollChannelQR(res.session_id)
          if (st.status === 'confirmed') {
            stopPolling()
            setQrState(null)
            toast(
              platform === 'weixin'
                ? (zh ? '微信已扫码连接并自动绑定！现在可以直接发消息。' : 'WeChat connected and paired! You can chat now.')
                : (zh ? '飞书机器人已自动创建并连接！' : 'Feishu bot created and connected!'),
            )
            if (st.pair_code) {
              toast(zh ? `在飞书给机器人发 /pair ${st.pair_code} 完成首次配对` : `Send /pair ${st.pair_code} to your Feishu bot`)
            }
            await load()
          } else if (st.status === 'expired') {
            stopPolling()
            setQrState((prev) => (prev ? { ...prev, status: 'expired' } : null))
          } else if (st.status === 'scaned') {
            setQrState((prev) => (prev ? { ...prev, status: 'scaned' } : null))
          }
        } catch {
          // Keep polling on transient network errors.
        }
      }, ms)
    } catch (e: unknown) {
      setError(e instanceof Error ? e.message : String(e))
    } finally {
      setQrLoading('')
    }
  }

  async function connectTelegram() {
    setTgBusy(true)
    setError('')
    try {
      const res = await api.connectTelegramQuick(tgToken.trim())
      setTgToken('')
      setTgConnected({
        username: res.bot_username,
        deepLink: res.deep_link,
        qrSvg: res.qr_svg,
        pairCode: res.pair_code,
      })
      toast(zh ? `已连接 @${res.bot_username}，扫码点 Start 即可配对` : `Connected @${res.bot_username}; scan QR and tap Start`)
      await load()
    } catch (e: unknown) {
      setError(e instanceof Error ? e.message : String(e))
    } finally {
      setTgBusy(false)
    }
  }

  async function connectQQ() {
    setQqBusy(true)
    setError('')
    try {
      const res = await api.connectQQQuick(qqToken.trim(), false)
      setQqToken('')
      setQqPairCode(res.pair_code)
      toast(zh ? `QQ 机器人 ${res.app_id} 已连接！在 QQ 发 /pair ${res.pair_code}` : `QQ Bot ${res.app_id} connected! Send /pair ${res.pair_code}`)
      await load()
    } catch (e: unknown) {
      setError(e instanceof Error ? e.message : String(e))
    } finally {
      setQqBusy(false)
    }
  }

  async function disconnect(platform: string) {
    setError('')
    try {
      await api.disconnectChannel(platform)
      if (platform === 'telegram') setTgConnected(null)
      if (platform === 'qq') setQqPairCode('')
      toast(zh ? `已断开 ${platform}` : `Disconnected ${platform}`)
      await load()
    } catch (e: unknown) {
      setError(e instanceof Error ? e.message : String(e))
    }
  }

  async function saveManualFeishuOrDingTalk() {
    setSavingAdv(true)
    setError('')
    try {
      const cur = await api.getChannels()
      const next: Record<string, unknown> = {
        enabled: true,
        weixin: { enabled: !!cur.config.weixin?.enabled, bot_id: cur.config.weixin?.bot_id || '', owner_user_id: cur.config.weixin?.owner_user_id || '' },
        feishu: {
          enabled: !!(fsAppId.trim() && (fsSecret.trim() || cur.config.feishu?.has_secret)),
          app_id: fsAppId.trim(),
          app_secret: fsSecret.trim(),
          domain: fsDomain.trim() || 'feishu',
        },
        qq: { enabled: !!cur.config.qq?.enabled, app_id: cur.config.qq?.app_id || '', sandbox: !!cur.config.qq?.sandbox },
        dingtalk: {
          enabled: !!(dtClientId.trim() && (dtSecret.trim() || cur.config.dingtalk?.has_secret)),
          client_id: dtClientId.trim(),
          client_secret: dtSecret.trim(),
        },
        telegram: { enabled: !!cur.config.telegram?.enabled },
      }
      await api.saveChannelsConfig(next)
      setFsSecret('')
      setDtSecret('')
      toast(zh ? '已保存并热生效' : 'Saved and activated')
      await load()
    } catch (e: unknown) {
      setError(e instanceof Error ? e.message : String(e))
    } finally {
      setSavingAdv(false)
    }
  }

  async function revokeBinding(bindingId: string) {
    try {
      await api.revokeChannelBinding(bindingId)
      toast(zh ? '已解绑' : 'Unbound')
      await load()
    } catch (e: unknown) {
      setError(e instanceof Error ? e.message : String(e))
    }
  }

  if (loading) {
    return <p class="muted">{zh ? '正在加载手机控制…' : 'Loading mobile control…'}</p>
  }

  const cardStyle = {
    border: '1px solid var(--border, #2a2f3a)',
    borderRadius: '12px',
    padding: '16px',
    marginBottom: '12px',
  }
  const inputStyle = {
    flex: 1,
    padding: '8px 10px',
    borderRadius: '8px',
    border: '1px solid var(--border, #2a2f3a)',
    background: 'var(--bg-elev, transparent)',
    color: 'inherit',
  }
  const badge = (active: boolean, err?: string) => (
    <span style={{
      fontSize: '12px',
      padding: '2px 8px',
      borderRadius: '999px',
      background: err ? 'rgba(217,83,79,0.18)' : active ? 'rgba(46,204,113,0.18)' : 'rgba(127,127,127,0.14)',
      color: err ? '#f28b82' : active ? '#2ecc71' : 'inherit',
    }}>
      {err ? (zh ? '连接异常' : 'Error') : active ? (zh ? '已连接' : 'Connected') : (zh ? '未连接' : 'Not connected')}
    </span>
  )

  return (
    <div style={{ maxWidth: '720px' }}>
      <p class="muted" style={{ marginBottom: '16px' }}>
        {zh
          ? '免公网 IP、免手动重启。扫码或粘一行凭据即可立刻用微信、飞书、Telegram 或 QQ 遥控 OpenPanda。'
          : 'No public IP or restart needed. Scan a QR code or paste one token to control OpenPanda from WeChat, Feishu, Telegram, or QQ.'}
      </p>

      {error && (
        <div style={{ ...cardStyle, borderColor: '#d9534f', color: '#f28b82' }}>
          {error}
        </div>
      )}

      {/* Active QR Code Drawer */}
      {qrState && (
        <div style={{ ...cardStyle, borderColor: '#2ecc71', textAlign: 'center', padding: '20px' }}>
          <div style={{ fontWeight: 700, fontSize: '15px', marginBottom: '8px' }}>
            {qrState.platform === 'weixin'
              ? (zh ? '请用手机微信「发现 → 扫一扫」' : 'Scan with WeChat on your phone')
              : (zh ? '请用手机飞书扫一扫，一键创建并绑定机器人' : 'Scan with Feishu to auto-create & connect bot')}
          </div>
          {qrState.qrSvg ? (
            <div
              style={{ width: '210px', height: '210px', margin: '12px auto', background: '#fff', padding: '8px', borderRadius: '10px' }}
              dangerouslySetInnerHTML={{ __html: qrState.qrSvg }}
            />
          ) : (
            <a href={qrState.qrUrl} target="_blank" rel="noreferrer">{qrState.qrUrl}</a>
          )}
          <div class="muted" style={{ fontSize: '13px', marginBottom: '10px' }}>
            {qrState.status === 'scaned'
              ? (zh ? '已扫码，请在手机上点击「确认授权」…' : 'Scanned! Tap Confirm on your phone…')
              : qrState.status === 'expired'
                ? (zh ? '二维码已过期，请重新生成' : 'QR code expired, please retry')
                : (zh ? '等待扫码中（无需手动输入任何配对码）…' : 'Waiting for scan…')}
          </div>
          <div style={{ display: 'flex', justifyContent: 'center', gap: '8px' }}>
            {qrState.status === 'expired' && (
              <button type="button" class="btn primary" onClick={() => startQR(qrState.platform)}>
                {zh ? '刷新二维码' : 'Refresh QR'}
              </button>
            )}
            <button type="button" class="btn" onClick={() => { stopPolling(); setQrState(null) }}>
              {zh ? '取消' : 'Cancel'}
            </button>
          </div>
        </div>
      )}

      {/* Card 1: WeChat (1-scan iLink Bot) */}
      <div style={cardStyle}>
        <div style={{ display: 'flex', justifyContent: 'space-between', alignItems: 'center', gap: '12px' }}>
          <div>
            <div style={{ display: 'flex', alignItems: 'center', gap: '8px' }}>
              <strong>{zh ? '微信（个人号扫码即连）' : 'WeChat (One-Scan iLink Bot)'}</strong>
              {badge(isEnabled('weixin'), liveOf('weixin')?.last_error)}
            </div>
            <div class="muted" style={{ fontSize: '12px', marginTop: '4px' }}>
              {zh
                ? '官方 iLink 长轮询协议，无需企业微信、无需填任何密钥。扫完码即可直接在微信里发消息。'
                : 'Official iLink long-polling. No WeCom or API keys needed—just scan and chat.'}
            </div>
          </div>
          <div style={{ display: 'flex', gap: '8px', flexShrink: 0 }}>
            <button type="button" class="btn primary" disabled={qrLoading === 'weixin'} onClick={() => startQR('weixin')}>
              {qrLoading === 'weixin'
                ? (zh ? '获取中…' : 'Loading…')
                : isEnabled('weixin')
                  ? (zh ? '重新扫码' : 'Re-scan')
                  : (zh ? '扫码连接' : 'Scan QR')}
            </button>
            {isEnabled('weixin') && (
              <button type="button" class="btn" onClick={() => disconnect('weixin')}>
                {zh ? '断开' : 'Disconnect'}
              </button>
            )}
          </div>
        </div>
      </div>

      {/* Card 2: Feishu / Lark (1-scan Auto-Provision) */}
      <div style={cardStyle}>
        <div style={{ display: 'flex', justifyContent: 'space-between', alignItems: 'center', gap: '12px' }}>
          <div>
            <div style={{ display: 'flex', alignItems: 'center', gap: '8px' }}>
              <strong>{zh ? '飞书 / Lark（一键扫码建 Bot）' : 'Feishu / Lark (One-Scan Bot)'}</strong>
              {badge(isEnabled('feishu'), liveOf('feishu')?.last_error)}
            </div>
            <div class="muted" style={{ fontSize: '12px', marginTop: '4px' }}>
              {zh
                ? '手机飞书扫一扫自动创建并配置 WebSocket 机器人，支持交互式审批卡片，免去开放平台繁琐配置。'
                : 'Scan with Feishu to auto-provision a WebSocket bot with interactive approval cards.'}
            </div>
          </div>
          <div style={{ display: 'flex', gap: '8px', flexShrink: 0 }}>
            <button type="button" class="btn primary" disabled={qrLoading === 'feishu'} onClick={() => startQR('feishu', 'feishu')}>
              {qrLoading === 'feishu'
                ? (zh ? '获取中…' : 'Loading…')
                : isEnabled('feishu')
                  ? (zh ? '重新扫码' : 'Re-scan')
                  : (zh ? '扫码连接' : 'Scan QR')}
            </button>
            {isEnabled('feishu') && (
              <button type="button" class="btn" onClick={() => disconnect('feishu')}>
                {zh ? '断开' : 'Disconnect'}
              </button>
            )}
          </div>
        </div>
      </div>

      {/* Card 3: Telegram (Paste 1 Token -> Scan Start QR) */}
      <div style={cardStyle}>
        <div style={{ display: 'flex', justifyContent: 'space-between', alignItems: 'center', gap: '12px' }}>
          <div style={{ display: 'flex', alignItems: 'center', gap: '8px' }}>
            <strong>Telegram</strong>
            {badge(isEnabled('telegram'), liveOf('telegram')?.last_error)}
          </div>
          <div style={{ display: 'flex', gap: '8px', alignItems: 'center' }}>
            <a href="https://t.me/BotFather" target="_blank" rel="noreferrer" style={{ fontSize: '12px' }}>
              {zh ? '打开 @BotFather 获取 Token ↗' : 'Open @BotFather ↗'}
            </a>
            {isEnabled('telegram') && (
              <button type="button" class="btn" onClick={() => disconnect('telegram')}>
                {zh ? '断开' : 'Disconnect'}
              </button>
            )}
          </div>
        </div>
        <div class="muted" style={{ fontSize: '12px', marginTop: '4px', marginBottom: '10px' }}>
          {zh
            ? '只需粘贴 @BotFather 给你的 BotToken，自动生成一键 Start 二维码，手机扫码点 Start 秒绑（免手打配对码）。'
            : 'Paste your @BotFather BotToken to generate a one-tap Start QR code.'}
        </div>
        <div style={{ display: 'flex', gap: '8px' }}>
          <input
            type="password"
            style={inputStyle}
            value={tgToken}
            onInput={(e) => setTgToken((e.target as HTMLInputElement).value)}
            placeholder={isEnabled('telegram') ? (zh ? '已保存 Token（留空点右侧重新生成配对二维码）' : 'Saved (click button to regenerate QR)') : '123456789:ABCdef...'}
          />
          <button type="button" class="btn primary" disabled={tgBusy || (!tgToken.trim() && !isEnabled('telegram'))} onClick={connectTelegram}>
            {tgBusy ? (zh ? '连接中…' : 'Connecting…') : (zh ? '连接并生成二维码' : 'Connect & QR')}
          </button>
        </div>
        {tgConnected && (
          <div style={{ marginTop: '12px', display: 'flex', gap: '16px', alignItems: 'center', padding: '12px', borderRadius: '8px', background: 'rgba(127,127,127,0.08)' }}>
            {tgConnected.qrSvg && (
              <div
                style={{ width: '132px', height: '132px', flexShrink: 0, background: '#fff', padding: '6px', borderRadius: '8px' }}
                dangerouslySetInnerHTML={{ __html: tgConnected.qrSvg }}
              />
            )}
            <div>
              <div style={{ fontWeight: 600 }}>@{tgConnected.username}</div>
              <div class="muted" style={{ fontSize: '12px', margin: '4px 0 8px' }}>
                {zh ? '手机扫描左侧二维码（或直接点击下方链接），在 Telegram 中点一下 Start 即可完成配对：' : 'Scan the QR code or open the link below, then tap Start in Telegram:'}
              </div>
              <a href={tgConnected.deepLink} target="_blank" rel="noreferrer" style={{ fontSize: '13px', wordBreak: 'break-all' }}>
                {tgConnected.deepLink}
              </a>
            </div>
          </div>
        )}
      </div>

      {/* Card 4: QQ Bot (1-line AppID:AppSecret paste) */}
      <div style={cardStyle}>
        <div style={{ display: 'flex', justifyContent: 'space-between', alignItems: 'center', gap: '12px' }}>
          <div style={{ display: 'flex', alignItems: 'center', gap: '8px' }}>
            <strong>{zh ? 'QQ 官方机器人' : 'QQ Official Bot'}</strong>
            {badge(isEnabled('qq'), liveOf('qq')?.last_error)}
          </div>
          <div style={{ display: 'flex', gap: '8px', alignItems: 'center' }}>
            <a href="https://q.qq.com/qqbot/openclaw/index.html" target="_blank" rel="noreferrer" style={{ fontSize: '12px' }}>
              {zh ? '打开 QQ 开放平台扫码秒建 ↗' : 'Open QQ Bot Portal ↗'}
            </a>
            {isEnabled('qq') && (
              <button type="button" class="btn" onClick={() => disconnect('qq')}>
                {zh ? '断开' : 'Disconnect'}
              </button>
            )}
          </div>
        </div>
        <div class="muted" style={{ fontSize: '12px', marginTop: '4px', marginBottom: '10px' }}>
          {zh
            ? '点右上角链接用手机 QQ 扫码 10 秒建好机器人，把 AppID:AppSecret 粘进下方一栏即可（免公网 IP）。'
            : 'Scan with mobile QQ on the portal to create a bot in seconds, then paste AppID:AppSecret below.'}
        </div>
        <div style={{ display: 'flex', gap: '8px' }}>
          <input
            type="password"
            style={inputStyle}
            value={qqToken}
            onInput={(e) => setQqToken((e.target as HTMLInputElement).value)}
            placeholder="AppID:AppSecret"
          />
          <button type="button" class="btn primary" disabled={qqBusy || !qqToken.trim()} onClick={connectQQ}>
            {qqBusy ? (zh ? '连接中…' : 'Connecting…') : (zh ? '一键连接' : 'Connect')}
          </button>
        </div>
        {qqPairCode && (
          <div style={{ marginTop: '10px', padding: '10px 12px', borderRadius: '8px', background: 'rgba(127,127,127,0.08)', fontSize: '13px' }}>
            {zh ? `在手机 QQ 给你的机器人发送：` : 'Send to your QQ bot:'}{' '}
            <code style={{ fontWeight: 700 }}>/pair {qqPairCode}</code>
          </div>
        )}
      </div>

      {/* Paired Accounts List */}
      {bindings.length > 0 && (
        <div style={cardStyle}>
          <div style={{ fontWeight: 600, marginBottom: '8px' }}>
            {zh ? `已绑定手机账号（${bindings.length}）` : `Paired phone accounts (${bindings.length})`}
          </div>
          {bindings.map((b) => (
            <div key={b.binding_id} style={{ display: 'flex', justifyContent: 'space-between', alignItems: 'center', padding: '6px 0', borderTop: '1px solid var(--border, #2a2f3a)' }}>
              <div>
                <span style={{ fontWeight: 600, textTransform: 'uppercase', marginRight: '8px' }}>{b.platform}</span>
                <span>{b.display_name || b.external_user_id}</span>
              </div>
              <button type="button" class="btn" onClick={() => revokeBinding(b.binding_id)}>
                {zh ? '解绑' : 'Unbind'}
              </button>
            </div>
          ))}
        </div>
      )}

      {/* Collapsible Advanced: Manual Feishu / DingTalk */}
      <div style={{ marginTop: '12px' }}>
        <button type="button" class="btn" onClick={() => setShowAdvanced(!showAdvanced)}>
          {showAdvanced
            ? (zh ? '收起高级配置（飞书手动凭据 / 钉钉）' : 'Hide advanced (manual Feishu / DingTalk)')
            : (zh ? '展开高级配置（已有飞书 AppID / 钉钉 Stream）' : 'Advanced (manual Feishu / DingTalk)')}
        </button>
        {showAdvanced && (
          <div style={{ ...cardStyle, marginTop: '10px' }}>
            <div style={{ fontWeight: 600, marginBottom: '8px' }}>{zh ? '飞书手动凭据（兜底）' : 'Feishu manual credentials'}</div>
            <div style={{ display: 'grid', gap: '8px', marginBottom: '12px' }}>
              <input style={inputStyle} value={fsAppId} onInput={(e) => setFsAppId((e.target as HTMLInputElement).value)} placeholder="Feishu App ID (cli_xxx)" />
              <input type="password" style={inputStyle} value={fsSecret} onInput={(e) => setFsSecret((e.target as HTMLInputElement).value)} placeholder="Feishu App Secret" />
            </div>
            <div style={{ fontWeight: 600, marginBottom: '8px' }}>{zh ? '钉钉 Stream 机器人' : 'DingTalk Stream Bot'}</div>
            <div style={{ display: 'grid', gap: '8px', marginBottom: '12px' }}>
              <input style={inputStyle} value={dtClientId} onInput={(e) => setDtClientId((e.target as HTMLInputElement).value)} placeholder="DingTalk Client ID (AppKey)" />
              <input type="password" style={inputStyle} value={dtSecret} onInput={(e) => setDtSecret((e.target as HTMLInputElement).value)} placeholder="DingTalk Client Secret" />
            </div>
            <button type="button" class="btn primary" disabled={savingAdv} onClick={saveManualFeishuOrDingTalk}>
              {savingAdv ? (zh ? '保存中…' : 'Saving…') : (zh ? '保存并热启动' : 'Save & Activate')}
            </button>
          </div>
        )}
      </div>
    </div>
  )
}
