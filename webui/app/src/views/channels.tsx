// SPDX-License-Identifier: AGPL-3.0-or-later

import { useEffect, useRef, useState } from 'preact/hooks'
import { api } from '../api/client'
import { Icon } from '../components/icons'
import { confirmDialog } from '../components/confirm'
import { toast } from '../components/toast'
import { useLocaleRerender } from '../hooks'
import { t } from '../i18n'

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

/** Mobile Control view:
 *  - WeChat: 1-click official iLink QR scan (0 fields, auto-paired)
 *  - Feishu: 1-click official QR bot registration (0 fields, manual fallback)
 *  - Telegram: paste BotToken -> scannable Deep-Link Start QR (zero typing)
 *  - QQ Bot: link to QQ OpenClaw quick-create -> 1-line AppID:AppSecret paste
 *  - Advanced/Enterprise (manual Feishu, DingTalk) collapsed below. */
export function ChannelsSection() {
  useLocaleRerender()
  const [loading, setLoading] = useState(true)
  const [error, setError] = useState('')
  const [platforms, setPlatforms] = useState<string[]>([])
  const [live, setLive] = useState<LiveDriver[]>([])
  const [bindings, setBindings] = useState<BindingRow[]>([])

  // Active QR scan flow (WeChat / Feishu)
  const [qrLoading, setQrLoading] = useState<'' | 'weixin' | 'feishu'>('')
  const [qrState, setQrState] = useState<QRModalState | null>(null)
  const pollTimer = useRef<number | null>(null)
  const pollGen = useRef(0)
  const pollInFlight = useRef(false)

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
    pollGen.current += 1
    pollInFlight.current = false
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
    const gen = pollGen.current
    setQrLoading(platform)
    setError('')
    try {
      const res = await api.startChannelQR(platform, domain)
      if (gen !== pollGen.current) return
      setQrState({
        platform,
        sessionId: res.session_id,
        qrSvg: res.qr_svg,
        qrUrl: res.qr_url,
        status: 'wait',
      })
      const ms = Math.max(2000, (res.interval ?? 2) * 1000)
      pollTimer.current = window.setInterval(async () => {
        if (pollInFlight.current || gen !== pollGen.current) return
        pollInFlight.current = true
        try {
          const st = await api.pollChannelQR(res.session_id)
          if (gen !== pollGen.current) return
          if (st.status === 'confirmed') {
            stopPolling()
            setQrState(null)
            toast(t(platform === 'weixin' ? 'channels.toast.weixinConnected' : 'channels.toast.feishuConnected'), 'success')
            if (st.pair_code) {
              toast(t('channels.toast.feishuPair', { code: st.pair_code }), 'info')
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
        } finally {
          if (gen === pollGen.current) pollInFlight.current = false
        }
      }, ms)
    } catch (e: unknown) {
      if (gen === pollGen.current) setError(e instanceof Error ? e.message : String(e))
    } finally {
      if (gen === pollGen.current) setQrLoading('')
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
      toast(t('channels.toast.tgConnected', { username: res.bot_username }), 'success')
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
      toast(t('channels.toast.qqConnected', { appId: res.app_id, code: res.pair_code }), 'success')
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
      toast(t('channels.toast.disconnected', { platform }), 'success')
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
        wecom: {
          enabled: !!cur.config.wecom?.enabled,
          corp_id: cur.config.wecom?.corp_id || '',
          agent_id: cur.config.wecom?.agent_id || 0,
          callback_listen: cur.config.wecom?.callback_listen || '',
          callback_path: cur.config.wecom?.callback_path || '',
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
      toast(t('channels.toast.saved'), 'success')
      await load()
    } catch (e: unknown) {
      setError(e instanceof Error ? e.message : String(e))
    } finally {
      setSavingAdv(false)
    }
  }

  async function revokeBinding(bindingId: string) {
    const row = bindings.find((b) => b.binding_id === bindingId)
    const ok = await confirmDialog({
      title: t('channels.confirmUnbindTitle'),
      message: t('channels.confirmUnbindMsg', {
        platform: row?.platform ?? '',
        name: row?.display_name || row?.external_user_id || bindingId,
      }),
      confirmLabel: t('channels.action.unbind'),
      danger: true,
    })
    if (!ok) return
    try {
      await api.revokeChannelBinding(bindingId)
      toast(t('channels.toast.unbound'), 'success')
      await load()
    } catch (e: unknown) {
      setError(e instanceof Error ? e.message : String(e))
    }
  }

  if (loading) {
    return <p class="dim">{t('channels.loading')}</p>
  }

  const badge = (active: boolean, err?: string) => (
    <span class={`channels-status${err ? ' err' : active ? ' on' : ''}`}>
      {t(err ? 'channels.status.error' : active ? 'channels.status.connected' : 'channels.status.disconnected')}
    </span>
  )

  return (
    <div class="channels-page">
      <p class="channels-intro">{t('channels.intro')}</p>

      {error && (
        <div role="alert" class="channels-error">{error}</div>
      )}

      {qrState && (
        <div class="channels-card channels-qr-card">
          <div class="channels-qr-title">
            {t(qrState.platform === 'weixin' ? 'channels.qr.weixinTitle' : 'channels.qr.feishuTitle')}
          </div>
          {qrState.qrSvg ? (
            <div class="channels-qr-frame">
              <img
                src={`data:image/svg+xml;charset=utf-8,${encodeURIComponent(qrState.qrSvg)}`}
                alt={t(qrState.platform === 'weixin' ? 'channels.qr.weixinTitle' : 'channels.qr.feishuTitle')}
              />
            </div>
          ) : /^https?:\/\//i.test(qrState.qrUrl) ? (
            <a href={qrState.qrUrl} target="_blank" rel="noreferrer">{qrState.qrUrl}</a>
          ) : (
            <span>{qrState.qrUrl}</span>
          )}
          <p class="channels-qr-status">
            {t(qrState.status === 'scaned' ? 'channels.qr.scanned' : qrState.status === 'expired' ? 'channels.qr.expired' : 'channels.qr.waiting')}
          </p>
          <div class="channels-qr-actions">
            {qrState.status === 'expired' && (
              <button type="button" class="btn small primary" onClick={() => startQR(qrState.platform)}>
                {t('channels.qr.refresh')}
              </button>
            )}
            <button type="button" class="btn small" onClick={() => { stopPolling(); setQrState(null) }}>
              {t('channels.qr.cancel')}
            </button>
          </div>
        </div>
      )}

      <div class="channels-card">
        <div class="channels-card-top">
          <div class="channels-card-meta">
            <div class="channels-card-title-row">
              <span class="channels-card-title">{t('channels.weixin.title')}</span>
              {badge(isEnabled('weixin'), liveOf('weixin')?.last_error)}
            </div>
            <p class="channels-card-desc">{t('channels.weixin.desc')}</p>
          </div>
          <div class="channels-card-actions">
            <button type="button" class="btn small primary" disabled={qrLoading === 'weixin'} onClick={() => startQR('weixin')}>
              {qrLoading === 'weixin' ? t('channels.action.loading') : isEnabled('weixin') ? t('channels.action.rescan') : t('channels.action.scan')}
            </button>
            {isEnabled('weixin') && (
              <button type="button" class="btn small" onClick={() => disconnect('weixin')}>
                {t('channels.action.disconnect')}
              </button>
            )}
          </div>
        </div>
      </div>

      <div class="channels-card">
        <div class="channels-card-top">
          <div class="channels-card-meta">
            <div class="channels-card-title-row">
              <span class="channels-card-title">{t('channels.feishu.title')}</span>
              {badge(isEnabled('feishu'), liveOf('feishu')?.last_error)}
            </div>
            <p class="channels-card-desc">{t('channels.feishu.desc')}</p>
          </div>
          <div class="channels-card-actions">
            <button type="button" class="btn small primary" disabled={qrLoading === 'feishu'} onClick={() => startQR('feishu', 'feishu')}>
              {qrLoading === 'feishu' ? t('channels.action.loading') : isEnabled('feishu') ? t('channels.action.rescan') : t('channels.action.scan')}
            </button>
            {isEnabled('feishu') && (
              <button type="button" class="btn small" onClick={() => disconnect('feishu')}>
                {t('channels.action.disconnect')}
              </button>
            )}
          </div>
        </div>
      </div>

      <div class="channels-card">
        <div class="channels-card-top">
          <div class="channels-card-meta">
            <div class="channels-card-title-row">
              <span class="channels-card-title">Telegram</span>
              {badge(isEnabled('telegram'), liveOf('telegram')?.last_error)}
            </div>
            <p class="channels-card-desc">{t('channels.tg.desc')}</p>
          </div>
          <div class="channels-card-actions">
            <a class="channels-ext-link" href="https://t.me/BotFather" target="_blank" rel="noreferrer">
              {t('channels.tg.botFather')} <Icon name="external" size={12} />
            </a>
            {isEnabled('telegram') && (
              <button type="button" class="btn small" onClick={() => disconnect('telegram')}>
                {t('channels.action.disconnect')}
              </button>
            )}
          </div>
        </div>
        <div class="channels-row">
          <input
            type="password"
            class="input"
            value={tgToken}
            onInput={(e) => setTgToken((e.target as HTMLInputElement).value)}
            placeholder={isEnabled('telegram') ? t('channels.tg.savedPlaceholder') : '123456789:ABCdef...'}
          />
          <button type="button" class="btn small primary" disabled={tgBusy || (!tgToken.trim() && !isEnabled('telegram'))} onClick={connectTelegram}>
            {tgBusy ? t('channels.action.loading') : t('channels.action.connectQR')}
          </button>
        </div>
        {tgConnected && (
          <div class="channels-callout">
            {tgConnected.qrSvg && (
              <div class="channels-callout-qr">
                <img
                  src={`data:image/svg+xml;charset=utf-8,${encodeURIComponent(tgConnected.qrSvg)}`}
                  alt={`@${tgConnected.username}`}
                />
              </div>
            )}
            <div class="channels-callout-body">
              <span class="channels-callout-title">@{tgConnected.username}</span>
              <p class="channels-card-desc">{t('channels.tg.hint')}</p>
              {/^https?:\/\//i.test(tgConnected.deepLink) ? (
                <a class="channels-callout-link" href={tgConnected.deepLink} target="_blank" rel="noreferrer">
                  {tgConnected.deepLink}
                </a>
              ) : (
                <span class="channels-callout-link">{tgConnected.deepLink}</span>
              )}
            </div>
          </div>
        )}
      </div>

      <div class="channels-card">
        <div class="channels-card-top">
          <div class="channels-card-meta">
            <div class="channels-card-title-row">
              <span class="channels-card-title">{t('channels.qq.title')}</span>
              {badge(isEnabled('qq'), liveOf('qq')?.last_error)}
            </div>
            <p class="channels-card-desc">{t('channels.qq.desc')}</p>
          </div>
          <div class="channels-card-actions">
            <a class="channels-ext-link" href="https://q.qq.com/qqbot/openclaw/index.html" target="_blank" rel="noreferrer">
              {t('channels.qq.portal')} <Icon name="external" size={12} />
            </a>
            {isEnabled('qq') && (
              <button type="button" class="btn small" onClick={() => disconnect('qq')}>
                {t('channels.action.disconnect')}
              </button>
            )}
          </div>
        </div>
        <div class="channels-row">
          <input
            type="password"
            class="input"
            value={qqToken}
            onInput={(e) => setQqToken((e.target as HTMLInputElement).value)}
            placeholder="AppID:AppSecret"
          />
          <button type="button" class="btn small primary" disabled={qqBusy || !qqToken.trim()} onClick={connectQQ}>
            {qqBusy ? t('channels.action.loading') : t('channels.action.connect')}
          </button>
        </div>
        {qqPairCode && (
          <div class="channels-pair-hint">
            {t('channels.qq.pairHint')} <code>/pair {qqPairCode}</code>
          </div>
        )}
      </div>

      {bindings.length > 0 && (
        <div class="channels-card">
          <div class="channels-card-title">{t('channels.bindings.title', { count: bindings.length })}</div>
          <div class="channels-bindings">
            {bindings.map((b) => (
              <div key={b.binding_id} class="channels-binding-row">
                <div class="channels-binding-id">
                  <span class="channels-binding-platform">{b.platform}</span>
                  <span>{b.display_name || b.external_user_id}</span>
                </div>
                <button type="button" class="btn small" onClick={() => revokeBinding(b.binding_id)}>
                  {t('channels.action.unbind')}
                </button>
              </div>
            ))}
          </div>
        </div>
      )}

      <div class="channels-advanced-wrap">
        <button type="button" class="btn small" onClick={() => setShowAdvanced(!showAdvanced)}>
          <Icon name={showAdvanced ? 'chevron-down' : 'chevron-right'} size={13} />
          <span>{t(showAdvanced ? 'channels.adv.hide' : 'channels.adv.show')}</span>
        </button>
        {showAdvanced && (
          <div class="channels-card">
            <div class="channels-adv-group">
              <p class="channels-adv-title">{t('channels.adv.feishuTitle')}</p>
              <input class="input" value={fsAppId} onInput={(e) => setFsAppId((e.target as HTMLInputElement).value)} placeholder="Feishu App ID (cli_xxx)" />
              <input type="password" class="input" value={fsSecret} onInput={(e) => setFsSecret((e.target as HTMLInputElement).value)} placeholder="Feishu App Secret" />
            </div>
            <div class="channels-adv-group">
              <p class="channels-adv-title">{t('channels.adv.dingtalkTitle')}</p>
              <input class="input" value={dtClientId} onInput={(e) => setDtClientId((e.target as HTMLInputElement).value)} placeholder="DingTalk Client ID (AppKey)" />
              <input type="password" class="input" value={dtSecret} onInput={(e) => setDtSecret((e.target as HTMLInputElement).value)} placeholder="DingTalk Client Secret" />
            </div>
            <div>
              <button type="button" class="btn small primary" disabled={savingAdv} onClick={saveManualFeishuOrDingTalk}>
                {t(savingAdv ? 'channels.action.saving' : 'channels.action.saveActivate')}
              </button>
            </div>
          </div>
        )}
      </div>
    </div>
  )
}
