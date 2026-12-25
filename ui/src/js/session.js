let pendingRefresh;

async function refresh() {
  const send = () => fetch('/api/v1/auth/session', {
    method: 'POST',
    signal: AbortSignal.timeout(10000),
  });

  let response = await send();
  if (response.status === 409) {
    // A different tab or instance may still be writing the new cookies.
    await new Promise(resolve => setTimeout(resolve, 1000));
    response = await send();
  }
  return response.status;
}

export async function retryAfterSessionExpiry(signal, send) {
  try {
    return await send();
  } catch (error) {
    if (!error.sessionExpired || signal?.aborted) throw error;

    pendingRefresh ??= refresh().catch(() => 0).finally(() => { pendingRefresh = undefined; });
    const status = await pendingRefresh;
    if (signal?.aborted) throw error;
    if (status === 0 || status >= 500) {
      // The session may still be good, so the caller must not see a 401.
      throw Object.assign(new Error('Could not renew your session. Try again in a moment.'), { status });
    }
    if (status !== 204) throw error;
    return send();
  }
}
