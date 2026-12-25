// 浏览器 → 本 Worker(项目域名)→ 平台唯一链接 → Go 启动器
export default {
  async fetch(request, env) {
    const url = new URL(request.url);
    const origin = new URL(env.ORIGIN);

    const target = new URL(origin);
    target.pathname = url.pathname;
    target.search = url.search;

    const upstream = new Request(target, request);
    upstream.headers.set('X-Public-Host', url.host);
    upstream.headers.set('X-Proxy-Key', env.PROXY_KEY);
    upstream.headers.set('X-Client-IP', request.headers.get('CF-Connecting-IP') || '');

    // no-store 很重要:各项目的上游地址相同,缓存会串项目
    const response = await fetch(upstream, { redirect: 'manual', cache: 'no-store' });

    const location = response.headers.get('Location');
    if (location && response.status >= 300 && response.status < 400) {
      const to = new URL(location, target);
      if (to.host === origin.host) {
        to.protocol = url.protocol;
        to.host = url.host;
        const headers = new Headers(response.headers);
        headers.set('Location', to.href);
        return new Response(null, { status: response.status, headers });
      }
    }
    return response; // 原样返回,WebSocket 和 SSE 也适用
  },
};
