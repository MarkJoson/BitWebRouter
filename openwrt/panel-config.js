window.__METACUBEXD_CONFIG__ = {defaultBackendURL: location.origin + '/clash'};
window.campusRemoteConfig = async function (url) {
  async function post(path, body, csrf) {
    const response = await fetch('/api/v1/device/' + path, {
      method: 'POST',
      headers: {'Content-Type': 'application/json', 'X-CSRF-Token': csrf || ''},
      body: JSON.stringify(body)
    });
    const result = await response.json();
    if (!response.ok) throw new Error(result.detail || result.error);
    return result;
  }
  const session = await post('session', {});
  await post('proxy/remote', {value: url}, session.csrf);
};
