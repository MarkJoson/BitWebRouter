'use strict';
'require view';
'require rpc';
'require poll';
'require ui';
'require dom';

const status = rpc.declare({ object: 'campus-gateway', method: 'status', reject: true });
const disconnect = rpc.declare({ object: 'campus-gateway', method: 'disconnect', params: ['mac'], reject: true });
const accept = rpc.declare({ object: 'campus-gateway', method: 'claim_accept', params: ['id'], reject: true });
const reject = rpc.declare({ object: 'campus-gateway', method: 'claim_reject', params: ['id'], reject: true });

const setMaintenance = rpc.declare({ object: 'campus-gateway', method: 'maintenance_set', params: ['ip', 'mac', 'login'], reject: true });
const removeMaintenance = rpc.declare({ object: 'campus-gateway', method: 'maintenance_remove', params: ['mac'], reject: true });

const messages = {
    INVALID_LAN_IP: '请输入 LAN 内可用的设备 IPv4 地址',
    INVALID_MAC: '请输入有效的设备 MAC',
    MAC_REQUIRED: '未探测到设备，请核对 IP，或填写设备的 MAC 后保存',
    PAIR_CONFLICT: 'IP 与另一台设备冲突，请核对配对或移除旧记录',
    DEVICE_ALREADY_BOUND: '请先解除该设备原有的纳管关系',
    SHARED_LAN_REQUIRED: '维护设备功能需要单 LAN 模式',
	SERVICE_DISABLED: '服务已停用',
	SERVICE_UNAVAILABLE: '控制器未运行或暂时无法连接',
	INVALID_CONFIG: '站点配置无效，请检查配置文件',
	WAN_NOT_FOUND: '该设备的出口已释放',
	CLAIM_NOT_FOUND: '请求已过期或设备地址已变化'
};

return view.extend({
	handleSave: null,
	handleSaveApply: null,
	handleReset: null,

	render() {
		const body = E('div');
		const refresh = async () => {
			try {
				const result = await status();
				dom.content(body, result.error ? E('p', {}, messages[result.error] || result.error) : details(result));
			} catch (e) {
				dom.content(body, E('p', {}, '无法读取网关状态：' + e.message));
			}
		};
		function button(label, method, value) {
			return E('button', { 'class': 'btn', 'type': 'button', disabled: L.hasViewPermission() ? null : 'disabled',
				click: ui.createHandlerFn(null, async () => {
					try {
						const result = await method(value);
						if (result.error)
							throw new Error(messages[result.error] || result.error);
					} catch (e) {
						ui.addNotification(null, E('p', {}, '操作失败：' + e.message), 'error');
					}
					await refresh();
				})
			}, label);
		}
		function editor(entry) {
            const ip = E('input', {type:'text', placeholder:'192.168.30.10', value: entry.ip || ''});
            const mac = E('input', {type:'text', placeholder:'留空以探测在线设备', value: entry.mac || ''});
            if (entry.mac) mac.readOnly = true;
            const login = E('input', {type:'checkbox'});
            login.checked = !!entry.login;
            const feedback = E('p', {role:'alert'});
            ui.showModal('设置维护设备', [
                E('p', {}, [E('label', {}, ['设备静态 IP ', ip])]),
                E('p', {}, [E('label', {}, ['设备 MAC ', mac])]),
                E('p', {}, [E('label', {}, [login, ' 由此设备自动登录校园网'])]),
                E('p', {}, '保存为登录设备后，它会接替原登录设备。'), feedback,
                E('div', {class:'right'}, [
                    E('button', {class:'btn',click:ui.hideModal}, '取消'), ' ',
                    E('button', {class:'btn cbi-button-positive',click:ui.createHandlerFn(null, async () => {
                        try {
                            const result = await setMaintenance(ip.value.trim(),mac.value.trim(),login.checked);
                            if(result.error) throw new Error(messages[result.error] || result.error);
                            ui.hideModal();
                            await refresh();
                        } catch(e) {feedback.textContent=e.message;}
                    })}, '保存')
                ])
            ]);
        }
        function maintenance(result) {
            const states={DISCONNECTED:'等待设备上线', ALLOCATING:'正在获取地址', CHECKING:'正在检查认证', AUTH_REQUIRED:'等待自动登录', ACTIVE:'已联网', DEGRADED:'认证探测异常', ERROR:'出口故障', RELEASING:'正在回收'};
            const rows=[E('tr', {class:'tr table-titles'}, ['静态 IP','MAC','用途','状态','操作'].map(t=>E('th',{class:'th'},t)))];
            for (const m of (result.maintenance || []).sort((a,b)=>a.mac.localeCompare(b.mac))) {
                rows.push(E('tr',{class:'tr'},[
                    E('td',{},m.ip), E('td',{},m.mac), E('td',{},m.login?'自动登录':'共享出口'),
                    E('td',{},!m.valid?'配对已失效':m.online?'在线':'等待接入'),
                    E('td',{},[E('button',{class:'btn',disabled:L.hasViewPermission()?null:'disabled',click:()=>editor(m)},m.valid?'编辑':'重新确认'), ' ',button('移除',removeMaintenance,m.mac)])
                ]));
            }
            return [E('h3',{},'维护设备'),E('p',{},result.lan+' · 维护 WAN：'+(states[result.maintenance_status]||'未知')),
                E('p',{},'登记设备已有的静态 IP，指定一台运行自动登录程序的设备。组内设备共用该出口。'),
                rows.length>1?E('table',{class:'table'},rows):E('p',{},'尚未登记维护设备'),
                E('button',{class:'btn',disabled:L.hasViewPermission()?null:'disabled',click:()=>editor({})},'添加维护设备')];
        }
        function details(result) {
			const data = result.data;
			const h = data.health;
			const rows = [E('tr', { 'class': 'tr table-titles' },
				['出口所属设备 MAC', '局域网 IP', '操作'].map(t => E('th', { 'class': 'th' }, t)))];
			for (const m of (data.members || []).sort((a, b) => a.mac.localeCompare(b.mac))) {
				rows.push(E('tr', { 'class': 'tr' }, [E('td', {}, m.mac), E('td', {}, m.ip || '离线'),
					E('td', {}, button('断开整个出口', disconnect, m.mac))]));
			}
			const total = Object.values(h.wans).reduce((a, b) => a + b, 0);
			const sections = [E('h3', {}, '网关状态'),
				E('p', {}, '在线设备 ' + h.devices + ' · 纳管记录 ' + h.bindings + ' · 已分配出口 ' + total +
					' · 转发状态' + (h.policy_ready ? '正常' : '等待') + ' · DHCP 获取地址失败 ' + h.dhcp_failures),
				E('h3', {}, '设备出口'), rows.length > 1 ? E('table', { 'class': 'table' }, rows) : E('p', {}, '当前没有已分配的出口')];
			sections.push(...maintenance(result));
			if (result.claims && result.claims.length) {
				sections.push(E('h3', {}, '旧版配置的纳管请求'));
				for (const c of result.claims)
					sections.push(E('p', {}, [document.createTextNode(c.target.mac + ' · ' + c.target.ip + ' '),
						button('批准', accept, c.id), button('拒绝', reject, c.id)]));
			}
			return sections;
		}
		refresh();
		poll.add(refresh, 5);
		return E('div', {}, [E('h2', {}, '校园网关'), body]);
	}
});
