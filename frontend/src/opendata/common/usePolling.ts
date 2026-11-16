import { useCallback, useEffect, useRef, useState } from 'react';

export interface PollingResult<T> {
  data: T | null;
  loading: boolean;
  error: string;
  refresh: () => void;
}

export interface PollingDriverOptions {
  intervalMs: number;
  isHidden: () => boolean;
  subscribeVisibility: (cb: () => void) => () => void;
  setIntervalFn: (cb: () => void, ms: number) => number;
  clearIntervalFn: (id: number) => void;
  onRun: () => void;
}

export function startPollingDriver(opts: PollingDriverOptions): () => void {
  let hasRun = false;
  let missedWhileHidden = false;

  const tryRun = () => {
    if (opts.isHidden()) {
      if (hasRun) {
        missedWhileHidden = true;
      }
      return;
    }
    hasRun = true;
    missedWhileHidden = false;
    opts.onRun();
  };

  tryRun();

  const unsubscribeVisibility = opts.subscribeVisibility(() => {
    if (!opts.isHidden() && (!hasRun || missedWhileHidden)) {
      tryRun();
    }
  });

  if (opts.intervalMs <= 0) {
    return () => {
      unsubscribeVisibility();
    };
  }

  const id = opts.setIntervalFn(tryRun, opts.intervalMs);
  return () => {
    unsubscribeVisibility();
    opts.clearIntervalFn(id);
  };
}

export function usePolling<T>(
  fetcher: (signal?: AbortSignal) => Promise<T>,
  intervalMs: number,
  key: string,
  enabled = true,
  refreshToken?: string | number,
): PollingResult<T> {
  const fetcherRef = useRef(fetcher);
  useEffect(() => {
    fetcherRef.current = fetcher;
  });

  const [manualTick, setManualTick] = useState(0);
  const refresh = useCallback(() => {
    setManualTick(t => t + 1);
  }, []);

  const [resolved, setResolved] = useState<{
    key: string;
    data: T | null;
    error: string;
  }>({ key: '', data: null, error: '' });

  useEffect(() => {
    if (!enabled) return;
    let cancelled = false;
    let seq = 0;
    let activeCtrl: AbortController | null = null;

    const run = () => {
      const mySeq = ++seq;
      activeCtrl?.abort();
      const ctrl = typeof AbortController !== 'undefined' ? new AbortController() : null;
      activeCtrl = ctrl;

      fetcherRef
        .current(ctrl?.signal)
        .then(d => {
          if (!cancelled && mySeq === seq) {
            setResolved({
              key,
              data: d,
              error: '',
            });
          }
        })
        .catch((e: { name?: string; code?: string; response?: { data?: unknown }; message?: string }) => {
          if (
            cancelled ||
            mySeq !== seq ||
            e?.name === 'CanceledError' ||
            e?.name === 'AbortError' ||
            e?.code === 'ERR_CANCELED'
          ) {
            return;
          }
          const msg =
            typeof e.response?.data === 'string' && e.response.data.trim()
              ? e.response.data.trim()
              : e.message || 'request failed';
          setResolved(prev => ({
            key,
            data: prev.key === key ? prev.data : null,
            error: msg,
          }));
        });
    };

    const cleanupDriver = startPollingDriver({
      intervalMs,
      isHidden: () => typeof document !== 'undefined' && document.visibilityState === 'hidden',
      subscribeVisibility: cb => {
        if (typeof document === 'undefined') {
          return () => {};
        }
        document.addEventListener('visibilitychange', cb);
        return () => document.removeEventListener('visibilitychange', cb);
      },
      setIntervalFn: (cb, ms) => window.setInterval(cb, ms),
      clearIntervalFn: id => window.clearInterval(id),
      onRun: run,
    });

    return () => {
      cancelled = true;
      activeCtrl?.abort();
      cleanupDriver();
    };
  }, [intervalMs, key, enabled, refreshToken, manualTick]);

  const isCurrent = resolved.key === key;
  return {
    data: isCurrent ? resolved.data : null,
    loading: enabled && !isCurrent,
    error: isCurrent ? resolved.error : '',
    refresh,
  };
}
