'use strict'
'require baseclass'
'require rpc'
'require ui'
'require view.daed-router.community as community'
'require view.daed-router.access as access'
'require view.daed-router.maintenance-view as maintenanceView'
'require view.daed-router.log-view as logView'

// Reusable presentation only. Importing this module must not initialize a LuCI view.
var status = rpc.declare({ object: 'daed-router', method: 'status', expect: {}, raise: true })
var action = rpc.declare({ object: 'daed-router', method: 'action', params: ['action'], expect: {} })

return baseclass.extend({
  handleSave: null,
  handleSaveApply: null,
  handleReset: null,
  load: function () {
    return Promise.all([status(), maintenanceView.load()])
      .then(function (values) {
        var data = values[0]
        if (!data || typeof data.running !== 'boolean') return { issue: { code: 'rpc_error' } }
        data.maintenance = values[1]
        if (
          data.maintenance &&
          data.maintenance.job &&
          data.maintenance.job.action === 'update' &&
          ['queued', 'running'].indexOf(data.maintenance.job.state) !== -1
        )
          return data
        if (!data.running) return data
        return access.authorize().then(function (result) {
          data.authorized = result.authorized
          data.issue = result.issue
          return data
        })
      })
      .catch(function () {
        return { authorized: false, issue: { code: 'rpc_error' } }
      })
  },
  render: function (data) {
    var page = (window.location.pathname || '').split('/').pop()
    var routes = {
      resources: ['resources', '节点和订阅'],
      advanced: ['advanced', '高级设置'],
      logs: ['logs', '运行日志'],
    }
    var route = routes[page] || ['', '管理面板']
    if (page === 'logs' && (data.issue || !data.running || !data.authorized)) return logView.render()
    if (data.issue) return access.waitForBoot(this, data, E('div', {}, [community.render(), access.render(data.issue)]))
    var updating = maintenanceView.render(data.maintenance)
    if (updating) return E('div', {}, [community.render(), updating])
    if (!data.running) {
      var stopped = E('div', {}, [
        community.render(),
        E('p', {}, 'NaiLink 服务未运行。'),
        E(
          'button',
          {
            class: 'cbi-button cbi-button-action',
            click: ui.createHandlerFn(this, function () {
              return action('start').then(function (result) {
                if (!result.success) {
                  ui.addNotification(null, E('p', {}, result.message || '启动失败，请查看运行日志。'), 'error')
                  return
                }
                window.location.reload()
              })
            }),
          },
          '启动服务',
        ),
        E('p', {}, '启动失败时可查看“运行日志”。'),
      ])
      return access.waitForBoot(this, data, stopped)
    }
    if (!data.authorized) return E('div', {}, [community.render(), access.render()])
    return access.renderPanel(route, page === 'logs' ? logView.render : null)
  },
})
