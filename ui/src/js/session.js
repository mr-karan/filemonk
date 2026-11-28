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
  return response.ok;
}

export async function retryAfterSessionExpiry(signal, send) {
  try {
    return await send();
  } catch (error) {
    if (!error.sessionExpired || signal?.aborted) throw error;

    pendingRefresh ??= refresh().catch(() => false).finally(() => { pendingRefresh = undefined; });
    if (!(await pendingRefresh) || signal?.aborted) throw error;
    return send();
  }
}
