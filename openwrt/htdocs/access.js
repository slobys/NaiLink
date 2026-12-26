'use strict'
'require baseclass'
'require rpc'

var panelPath = '/cgi-bin/daed-router/'
var retrySeconds = [1, 2, 3, 5, 8, 10, 10, 10, 10]
// While the daemon maps its executable, don't let one late 502 cost the
// user a further 8–10 seconds. Retain a bounded backoff for genuine faults.
var frameRetrySeconds = [1, 2, 2, 2, 2, 2, 2, 3, 4, 5, 6, 8, 10, 10]

// iframe load fires for HTTP errors too, without exposing the status. Only
// retry our gateway's plain-text startup responses, never a running app.
function panelStarting(doc) {
  if (!doc || doc.contentType !== 'text/plain' || doc.location.pathname !== panelPath || !doc.body) return false
  return (
    [
      'NaiLink 服务暂时不可用，请重试或查看运行日志。',
      'NaiLink 尚未就绪，请重新启动服务。',
      'NaiLink 服务尚未就绪。',
    ].indexOf(doc.body.textContent.trim()) !== -1
  )
}

var messages = {
  session_expired: ['LuCI 登录已失效', '请退出路由器后台并重新登录，再打开 NaiLink。'],
  session_missing: ['没有取得有效的 LuCI 会话', '请重新加载后台；仍失败时，当前固件的 LuCI 会话接口可能不兼容。'],
  permission_denied: [
    '当前会话没有 NaiLink 管理权限',
    '请使用 root 重新登录；若仍失败，请从安装菜单更新插件以重新部署权限文件。',
  ],
  origin_rejected: [
    '网页来源校验未通过',
    '请使用路由器后台的原始地址打开 NaiLink，检查反向代理的域名、端口和 HTTPS 设置。',
  ],
  rpc_unavailable: ['LuCI 授权服务不可用', '无法连接 ubus/rpcd 或返回格式不兼容，请从安装菜单更新插件并重新登录。'],
  rpc_timeout: ['LuCI 授权服务响应超时', '路由器可能正忙，请稍后重试。'],
  rpc_error: ['无法读取 NaiLink 服务状态', 'LuCI RPC 请求失败；请重新加载，仍失败时检查插件安装和账户权限。'],
  gateway_missing: [
    '没有找到 NaiLink 网页网关',
    '当前固件的网页服务可能未启用 CGI，或插件文件不完整，请更新插件并检查固件的 CGI 支持。',
  ],
  gateway_unavailable: ['NaiLink 网页网关暂时不可用', '请稍后重试；若持续失败，请检查网页服务与插件安装。'],
  gateway_denied: ['网页服务拒绝了授权请求', '未收到插件的具体原因，请检查固件网页服务、反向代理及后台访问限制。'],
  invalid_response: ['网页网关返回内容异常', '可能被登录页面、反向代理或其他网页规则接管，请使用路由器原始地址重试。'],
  invalid_request: ['授权请求格式不兼容', '请重新加载后台，确保页面与安装的插件版本一致。'],
  network_error: ['无法连接 NaiLink 网页网关', '请检查与路由器的连接、浏览器拦截及反向代理设置，然后重试。'],
}

function failure(code, status) {
  return { authorized: false, issue: { code: code, status: status || 0 } }
}

return baseclass.extend({
  authorize: function () {
    // LuCI may replace the RPC session after the page environment was created.
    // Older LuCI releases without the getter still use the environment value.
    var session = typeof rpc.getSessionID === 'function' ? rpc.getSessionID() : L.env.sessionid
    if (typeof session !== 'string' || !/^[a-fA-F0-9]{32}$/.test(session) || /^0{32}$/.test(session))
      return Promise.resolve(failure('session_missing'))
    var controller = new AbortController()
    var timer = setTimeout(function () {
      controller.abort()
    }, 15000)
    return fetch(panelPath + 'session', {
      method: 'POST',
      credentials: 'same-origin',
      redirect: 'error',
      signal: controller.signal,
      headers: { 'Content-Type': 'application/json' },
      body: JSON.stringify({ session: session }),
    })
      .then(function (response) {
        if (response.status === 204 && !response.redirected) return { authorized: true }
        var defaults = {
          400: 'invalid_request',
          401: 'session_expired',
          403: 'gateway_denied',
          404: 'gateway_missing',
          405: 'gateway_missing',
          502: 'gateway_unavailable',
          503: 'gateway_unavailable',
          504: 'rpc_timeout',
        }
        var code = defaults[response.status] || (response.ok ? 'invalid_response' : 'gateway_unavailable')
        if ((response.headers.get('Content-Type') || '').indexOf('application/json') === -1)
          return failure(code, response.status)
        return response.json().then(
          function (body) {
            return failure(
              body && Object.prototype.hasOwnProperty.call(messages, body.code) ? body.code : code,
              response.status,
            )
          },
          function () {
            return failure(code, response.status)
          },
        )
      })
      .catch(function (error) {
        return failure(error && error.name === 'AbortError' ? 'rpc_timeout' : 'network_error')
      })
      .then(function (result) {
        clearTimeout(timer)
        return result
      })
  },
  // LuCI can start before the service is registered. Read status only,
  // then let the same view handle maintenance, authorization and errors.
  waitForBoot: function (view, data, fallback) {
    var attempt = data.bootAttempt || 0
    // An interrupted status request cannot tell us whether boot is pending.
    // Allow two reads before showing the original diagnostic. Never retry auth errors.
    var missed = data.statusMisses || 0
    var retryStatus = data.issue && data.issue.code === 'rpc_error' && missed < 2
    if (attempt >= retrySeconds.length || (data.issue ? !retryStatus : !data.boot_pending)) return fallback
    var notice = E(
      'div',
      { role: 'status', 'aria-live': 'polite' },
      retryStatus ? '正在重新读取 NaiLink 服务状态…' : '正在等待 NaiLink 管理服务启动，面板会自动打开。',
    )
    setTimeout(function () {
      if (!notice.isConnected) return
      return view.load().then(function (next) {
        if (!notice.isConnected) return
        next.bootAttempt = attempt + 1
        next.statusMisses = retryStatus ? missed + 1 : 0
        notice.replaceWith(view.render(next))
      })
    }, retrySeconds[attempt] * 1000)
    return notice
  },
  renderPanel: function (route, logFallback) {
    var attempt = 0
    var timer
    var notice
    var frame = E('iframe', {
      src: panelPath + (route[0] ? '#/' + route[0] : ''),
      title: 'NaiLink ' + route[1],
      style:
        'display:block;width:100%;height:calc(100vh - 160px);height:calc(100dvh - 160px);min-height:160px;border:0',
      load: function () {
        clearTimeout(timer)
        var doc = frame.contentDocument
        if (!panelStarting(doc)) {
          attempt = 0
          if (notice) notice.remove()
          notice = null
          frame.style.display = 'block'
          return
        }
        if (logFallback) {
          frame.replaceWith(logFallback())
          return
        }
        if (!notice) {
          frame.style.display = 'none'
          notice = E('div', { role: 'status', 'aria-live': 'polite' })
          frame.before(notice)
        }
        function retry() {
          if (frame.isConnected && frame.contentDocument === doc) frame.contentWindow.location.reload()
        }
        if (attempt < frameRetrySeconds.length) {
          if (!attempt) notice.textContent = '正在等待 NaiLink 服务就绪，面板会自动重试。'
          timer = setTimeout(retry, frameRetrySeconds[attempt++] * 1000)
          return
        }
        notice.replaceChildren(
          E('p', {}, 'NaiLink 服务仍不可用，请重试或查看运行日志。'),
          E(
            'button',
            {
              type: 'button',
              class: 'cbi-button cbi-button-action',
              style: 'min-height:44px',
              click: function () {
                attempt = 0
                notice.textContent = '正在重新连接 NaiLink…'
                retry()
              },
            },
            '重试',
          ),
        )
      },
    })
    return frame
  },
  render: function (issue) {
    issue = issue || { code: 'session_expired' }
    var code = Object.prototype.hasOwnProperty.call(messages, issue.code) ? issue.code : 'invalid_response'
    var message = messages[code]
    return E(
      'section',
      { role: 'alert', style: 'max-width:760px;margin:24px auto;padding:20px;line-height:1.7;overflow-wrap:anywhere' },
      [
        E('h3', {}, message[0]),
        E('p', {}, message[1]),
        E(
          'p',
          { style: 'color:var(--text-color-secondary,#666)' },
          '诊断代码：' + code + (issue.status ? ' · HTTP ' + issue.status : ''),
        ),
        E(
          'button',
          {
            class: 'cbi-button cbi-button-action',
            style: 'min-height:44px',
            click: function () {
              window.location.reload()
            },
          },
          '重新加载',
        ),
        E('p', {}, '此检查不会修改节点、订阅或代理配置。反馈问题时提供上面的诊断代码即可，无需密码或节点链接。'),
      ],
    )
  },
})
