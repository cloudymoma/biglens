import type {
  AddressRiskSource,
  PaymentAlert,
  PaymentAsset,
  PaymentFinalityLevel,
  PaymentHeads,
  PaymentHistoryScope,
  PaymentNetwork,
  PaymentTokenTier,
  PaymentTx,
} from '../../types';
import {
  detectAddressFamily,
  isValidAddressForChain,
  type AddressFamily,
} from './addressRiskTools.ts';

export { detectAddressFamily, isValidAddressForChain, type AddressFamily };

export interface PayAssetOption {
  id: PaymentAsset;
  label: string;
  enabled: boolean;
  note?: string;
}

export const PAY_ASSETS: PayAssetOption[] = [
  { id: 'USDT', label: 'USDT', enabled: true },
  { id: 'USDC', label: 'USDC', enabled: true },
  { id: 'ETH', label: 'ETH', enabled: true },
  { id: 'TRX', label: 'TRX', enabled: true },
  { id: 'BTC', label: 'BTC', enabled: true },
  { id: 'SOL', label: 'SOL', enabled: true },
];

// Asset -> supported networks table.
// Must stay in sync with payAssets in backend/chain_registry.go.
export const PAY_ASSET_NETWORKS: Record<PaymentAsset, PaymentNetwork[]> = {
  USDT: ['tron', 'eth', 'arb', 'op', 'base', 'sol'],
  USDC: ['eth', 'arb', 'op', 'base', 'sol'],
  ETH: ['eth', 'arb', 'op', 'base'],
  TRX: ['tron'],
  BTC: ['btc'],
  SOL: ['sol'],
};

export interface PayNetworkOption {
  id: PaymentNetwork;
  label: string;
  family: AddressFamily;
  placeholder: string;
  formatHint: string;
  addrExplorer: (addr: string) => string;
  blockExplorer: (block: number) => string;
}

export const PAY_NETWORKS: Record<PaymentNetwork, PayNetworkOption> = {
  tron: {
    id: 'tron',
    label: 'TRON',
    family: 'tron',
    placeholder: 'T… receiving address (34 base58 characters)',
    formatHint: 'Enter a TRON address starting with T (34 base58 characters).',
    addrExplorer: a => `https://tronscan.org/#/address/${a}`,
    blockExplorer: b => `https://tronscan.org/#/block/${b}`,
  },
  eth: {
    id: 'eth',
    label: 'Ethereum',
    family: 'evm',
    placeholder: '0x… receiving address (42 characters)',
    formatHint: 'Enter a 0x address (42 characters). ENS names are not supported.',
    addrExplorer: a => `https://etherscan.io/address/${a}`,
    blockExplorer: b => `https://etherscan.io/block/${b}`,
  },
  arb: {
    id: 'arb',
    label: 'Arbitrum',
    family: 'evm',
    placeholder: '0x… receiving address (42 characters)',
    formatHint: 'Enter a 0x address (42 characters). ENS names are not supported.',
    addrExplorer: a => `https://arbiscan.io/address/${a}`,
    blockExplorer: b => `https://arbiscan.io/block/${b}`,
  },
  op: {
    id: 'op',
    label: 'Optimism',
    family: 'evm',
    placeholder: '0x… receiving address (42 characters)',
    formatHint: 'Enter a 0x address (42 characters). ENS names are not supported.',
    addrExplorer: a => `https://optimistic.etherscan.io/address/${a}`,
    blockExplorer: b => `https://optimistic.etherscan.io/block/${b}`,
  },
  base: {
    id: 'base',
    label: 'Base',
    family: 'evm',
    placeholder: '0x… receiving address (42 characters)',
    formatHint: 'Enter a 0x address (42 characters). ENS names are not supported.',
    addrExplorer: a => `https://basescan.org/address/${a}`,
    blockExplorer: b => `https://basescan.org/block/${b}`,
  },
  btc: {
    id: 'btc',
    label: 'Bitcoin',
    family: 'btc',
    placeholder: 'bc1…, 1…, or 3… receiving address',
    formatHint: 'Enter a Bitcoin mainnet address (bc1…, 1…, or 3…).',
    addrExplorer: a => `https://mempool.space/address/${a}`,
    blockExplorer: b => `https://mempool.space/block/${b}`,
  },
  sol: {
    id: 'sol',
    label: 'Solana',
    family: 'sol',
    placeholder: 'Solana receiving address (32–44 base58 characters)',
    formatHint: 'Enter a Solana address (32–44 base58 characters).',
    addrExplorer: a => `https://solscan.io/account/${a}`,
    blockExplorer: b => `https://solscan.io/block/${b}`,
  },
};

// Official contracts per (asset, network), mirroring tokenRegistry in backend/chain_registry.go.
export const OFFICIAL_CONTRACTS: Record<string, { label: string; contract: string; tier: 'native' | 'bridged' }[]> = {
  'USDT:tron': [{ label: 'USDT', contract: 'TR7NHqjeKQxGTCi8q8ZY4pL8otSzgjLj6t', tier: 'native' }],
  'USDT:eth': [{ label: 'USDT', contract: '0xdac17f958d2ee523a2206206994597c13d831ec7', tier: 'native' }],
  'USDT:arb': [{ label: 'USD₮0', contract: '0xfd086bc7cd5c481dcc9c85ebe478a1c0b69fcbb9', tier: 'native' }],
  'USDT:op': [
    { label: 'USD₮0', contract: '0x01bff41798a0bcf287b996046ca68b395dbc1071', tier: 'native' },
    { label: 'USDT (bridged)', contract: '0x94b008aa00579c1307b0ef2c499ad98a8ce58e58', tier: 'bridged' },
  ],
  'USDT:base': [{ label: 'USDT (bridged)', contract: '0xfde4c96c8593536e31f229ea8f37b2ada2699bb2', tier: 'bridged' }],
  'USDT:sol': [{ label: 'USDT', contract: 'Es9vMFrzaCERmJfrF4H2FYD4KCoNkY11McCe8BenwNYB', tier: 'native' }],
  'USDC:eth': [{ label: 'USDC', contract: '0xa0b86991c6218b36c1d19d4a2e9eb0ce3606eb48', tier: 'native' }],
  'USDC:arb': [
    { label: 'USDC', contract: '0xaf88d065e77c8cc2239327c5edb3a432268e5831', tier: 'native' },
    { label: 'USDC.e (bridged)', contract: '0xff970a61a04b1ca14834a43f5de4533ebddb5cc8', tier: 'bridged' },
  ],
  'USDC:op': [
    { label: 'USDC', contract: '0x0b2c639c533813f4aa9d7837caf62653d097ff85', tier: 'native' },
    { label: 'USDC.e (bridged)', contract: '0x7f5c764cbc14f9669b88837ca1490cca17c31607', tier: 'bridged' },
  ],
  'USDC:base': [{ label: 'USDC', contract: '0x833589fcd6edb6e08f4c7c32d4f71b54bda02913', tier: 'native' }],
  'USDC:sol': [{ label: 'USDC', contract: 'EPjFWdd5AufqSSqeM2qN1xzybapC8G4wEGGkZwyTDt1v', tier: 'native' }],
};

export function networksForAssetAndFamily(asset: PaymentAsset, family: AddressFamily): PaymentNetwork[] {
  return PAY_ASSET_NETWORKS[asset].filter(n => PAY_NETWORKS[n].family === family);
}

export function fmtDurationSec(sec: number): string {
  const s = Math.max(0, Math.round(sec));
  if (s < 60) return `${s}s`;
  const m = Math.floor(s / 60);
  const rem = s % 60;
  return rem > 0 ? `${m}m ${rem}s` : `${m}m`;
}

// Settlement level copy (spec §5.2 & Phase 3 B3).
export function levelCopy(
  level: PaymentFinalityLevel,
  estSecLeft: number,
  network?: PaymentNetwork,
  block?: number,
  isToken?: boolean,
): string {
  switch (level) {
    case 'DANGER':
      if (network === 'btc' && block === 0) {
        return 'Unconfirmed in mempool (0 confirmations) — sender can still replace or double-spend (full-RBF default).';
      }
      return 'Failed / not genuine. Do not treat this as received.';
    case 'SOFT': {
      const eta = estSecLeft > 0 ? ` ~${fmtDurationSec(estSecLeft)} to final.` : '';
      return `In a block, but can still be reversed by a reorg.${eta}`;
    }
    case 'SAFE': {
      const eta = estSecLeft > 0 ? ` (~${fmtDurationSec(estSecLeft)} to final)` : '';
      return `Past the chain's safe head${eta}. A reversal would need an extraordinary reorg.`;
    }
    case 'FINALIZED':
      if (isToken === false) {
        return 'Final by consensus — cannot be reorged.';
      }
      return 'Final by consensus — cannot be reorged. Stablecoin issuers can still freeze addresses.';
  }
}

export function levelColors(level: PaymentFinalityLevel): {
  text: string;
  bg: string;
  border: string;
  bar: string;
} {
  switch (level) {
    case 'DANGER':
      return {
        text: 'text-red-300',
        bg: 'bg-red-500/15',
        border: 'border-red-500/40',
        bar: '#ef4444',
      };
    case 'SOFT':
      return {
        text: 'text-amber-300',
        bg: 'bg-amber-500/15',
        border: 'border-amber-500/40',
        bar: '#f59e0b',
      };
    case 'SAFE':
      return {
        text: 'text-sky-300',
        bg: 'bg-sky-500/15',
        border: 'border-sky-500/40',
        bar: '#38bdf8',
      };
    case 'FINALIZED':
      return {
        text: 'text-emerald-300',
        bg: 'bg-emerald-500/15',
        border: 'border-emerald-500/40',
        bar: '#10b981',
      };
  }
}

export function tierBadgeInfo(tier: PaymentTokenTier): {
  label: string;
  detail: string;
  className: string;
} {
  switch (tier) {
    case 'native':
      return {
        label: '✅ official',
        detail: 'Official issuer-native asset on this network.',
        className: 'bg-emerald-500/15 text-emerald-300 border-emerald-500/30',
      };
    case 'bridged':
      return {
        label: '⚠ bridged',
        detail: 'bridged version — not issuer-native; exchanges may not credit it',
        className: 'bg-amber-500/15 text-amber-300 border-amber-500/30',
      };
    case 'counterfeit':
      return {
        label: '🚨 counterfeit',
        detail: 'Unregistered token contract mimicking the official asset symbol — not genuine funds.',
        className: 'bg-red-500/15 text-red-300 border-red-500/30',
      };
    case 'unverified':
      return {
        label: '⚠ unverified token',
        detail:
          'Token metadata lookup failed — could not verify whether this mint mimics the official symbol.',
        className: 'bg-amber-500/15 text-amber-300 border-amber-500/30',
      };
    case 'other':
      return {
        label: 'unrelated token',
        detail: 'Unregistered token contract with a different symbol.',
        className: 'bg-zinc-800 text-zinc-400 border-zinc-700',
      };
  }
}

// Returns true when a row should be hidden by the "Hide zero-value & unrelated tokens"
// toggle (spec Task 13: hides `other` tier, standalone `dust`, and standalone `zero_value`,
// but NEVER hides `unverified` tokens, poisoning evidence, Scam Radar deployer hits,
// `rbf_signaled`, or any `DANGER` row).
export function shouldHideNoiseRow(
  tx: Pick<PaymentTx, 'level' | 'token_tier' | 'flags'>,
): boolean {
  if (tx.level === 'DANGER') {
    return false;
  }
  const hasCriticalOrPoisonFlag =
    tx.flags.includes('lookalike') ||
    tx.flags.includes('lookalike_known') ||
    tx.flags.includes('sent_to_lookalike') ||
    tx.flags.includes('counterfeit_token') ||
    tx.flags.includes('counterfeit_deployer') ||
    tx.flags.includes('counterparty_listed') ||
    tx.flags.includes('rbf_signaled') ||
    tx.flags.includes('failed');
  if (hasCriticalOrPoisonFlag) {
    return false;
  }
  if (tx.token_tier === 'other') {
    return true;
  }
  if (tx.flags.includes('zero_value') || tx.flags.includes('dust')) {
    return true;
  }
  return false;
}

export function formatTxTimeCell(
  tx: Pick<PaymentTx, 'timestamp' | 'block'>,
  network: PaymentNetwork,
): string {
  if (tx.timestamp) {
    return tx.timestamp.slice(5, 19).replace('T', ' ');
  }
  if (network === 'btc' && tx.block === 0) {
    return '0 conf';
  }
  return '—';
}

export function formatTxBlockCell(
  tx: Pick<PaymentTx, 'block' | 'level'>,
  network: PaymentNetwork,
): string {
  if (tx.block > 0) {
    return `#${tx.block.toLocaleString('en')}`;
  }
  if (network === 'btc') {
    return '0 conf (mempool)';
  }
  if (network === 'tron') {
    return tx.level === 'FINALIZED' ? 'solidified' : 'block pending';
  }
  return '—';
}

export function formatHeadRelation(
  tx: Pick<PaymentTx, 'block' | 'level'>,
  network: PaymentNetwork,
  heads?: PaymentHeads,
): string {
  const blockLabel =
    tx.block > 0
      ? network === 'sol'
        ? `slot #${tx.block.toLocaleString('en')}`
        : `block #${tx.block.toLocaleString('en')}`
      : network === 'btc'
        ? '0 confirmations (unconfirmed in mempool)'
        : network === 'tron'
          ? tx.level === 'FINALIZED'
            ? 'solidified on-chain'
            : 'block pending solidification'
          : 'block pending';
  if (!heads || heads.latest <= 0) return blockLabel;
  if (network === 'tron') {
    return `${blockLabel} · solidified at #${heads.finalized.toLocaleString('en')} · latest #${heads.latest.toLocaleString('en')}`;
  }
  if (network === 'sol') {
    return `${blockLabel} · finalized slot #${heads.finalized.toLocaleString('en')} · confirmed slot #${heads.safe.toLocaleString('en')} · processed slot #${heads.latest.toLocaleString('en')}`;
  }
  return `${blockLabel} · finalized at #${heads.finalized.toLocaleString('en')} · safe at #${heads.safe.toLocaleString('en')} · latest #${heads.latest.toLocaleString('en')}`;
}

export function computeTxConfirmations(
  tx: Pick<PaymentTx, 'block'>,
  network: PaymentNetwork,
  heads: Pick<PaymentHeads, 'latest'>,
): number | null {
  if (network === 'sol') return null;
  if (tx.block > 0) {
    if (heads.latest <= 0) return null;
    return heads.latest >= tx.block ? heads.latest - tx.block + 1 : 1;
  }
  return network === 'btc' ? 0 : null;
}

export function formatHistoryTruncationNote(
  network: PaymentNetwork,
  scope: Pick<PaymentHistoryScope, 'truncated' | 'truncated_failed_outgoing'>,
): string {
  const parts: string[] = [];
  if (scope.truncated) {
    if (network === 'sol') {
      parts.push('Showing the newest 40 transactions; older transfers in the 7-day window are not shown.');
    } else if (network === 'btc') {
      parts.push('Showing up to 8 pages (~200 transactions); older transfers in the 7-day window are not shown.');
    } else {
      parts.push('Showing the newest 1,000 transfers; older ones in the 7-day window are not shown.');
    }
  }
  if (scope.truncated_failed_outgoing) {
    parts.push('Older failed outgoing transfers in the 7-day window may be omitted (200-tx cap).');
  }
  return parts.join(' ');
}

export function summarizeHistorySourceErrors(
  network: PaymentNetwork,
  sources: Array<Pick<AddressRiskSource, 'id' | 'status' | 'error'>>,
): { primaryError: string; degradedNotice: string } {
  const primaryId = historySourceId(network);
  const primarySrc = sources.find(s => s.id === primaryId);
  const primaryError = primarySrc?.status === 'error' ? formatPayError(primarySrc.error) : '';

  const degradedParts: string[] = [];
  for (const s of sources) {
    if (s.id === primaryId || s.status !== 'error') continue;
    const label = PAY_SOURCE_LABELS[s.id] ?? s.id;
    degradedParts.push(`${label}: ${formatPayError(s.error)}`);
  }
  return {
    primaryError,
    degradedNotice:
      degradedParts.length > 0
        ? `Partial verification (${degradedParts.join(' · ')}) — settlement levels or local screening may be incomplete.`
        : '',
  };
}

export interface FlagMeta {
  id: string;
  label: string;
  severity: 'critical' | 'warning' | 'info';
  description: string;
}

export const FLAG_META: Record<string, FlagMeta> = {
  counterfeit_token: {
    id: 'counterfeit_token',
    label: 'counterfeit token',
    severity: 'critical',
    description:
      'Token contract is not in the official registry for this asset and network, but its symbol mimics the asset.',
  },
  sent_to_lookalike: {
    id: 'sent_to_lookalike',
    label: 'sent to lookalike',
    severity: 'critical',
    description:
      'Outgoing transfer (or failed/reverted attempt) of the official asset to an address sharing the first 4 and last 4 characters with an earlier counterparty.',
  },
  counterparty_listed: {
    id: 'counterparty_listed',
    label: 'counterparty listed',
    severity: 'critical',
    description:
      'Counterparty address matches local OFAC SDN, MEW darklist, or stablecoin freeze lists.',
  },
  failed: {
    id: 'failed',
    label: 'failed tx',
    severity: 'critical',
    description: 'Transaction reverted or failed on-chain; no funds were transferred.',
  },
  lookalike_known: {
    id: 'lookalike_known',
    label: 'known poisoner',
    severity: 'warning',
    description:
      'Counterparty matches the local Scam Radar corpus of known address-poisoning senders observed on-chain.',
  },
  counterfeit_deployer: {
    id: 'counterfeit_deployer',
    label: 'counterfeit deployer',
    severity: 'warning',
    description:
      'The token was created by — or the counterparty is — an address that deployed 3 or more contracts impersonating USDT/USDC on Ethereum (Scam Radar, from BigQuery public data). It may be a factory contract.',
  },
  lookalike: {
    id: 'lookalike',
    label: 'address poisoning / lookalike',
    severity: 'warning',
    description:
      'Counterparty shares the first 4 and last 4 characters with an earlier trusted counterparty in the 7-day window.',
  },
  zero_value: {
    id: 'zero_value',
    label: 'zero-value transfer',
    severity: 'warning',
    description:
      'Zero-value transfer on an official token contract — commonly used to plant lookalike addresses in transaction history without the owner’s signature.',
  },
  rbf_signaled: {
    id: 'rbf_signaled',
    label: 'RBF signaled',
    severity: 'warning',
    description:
      'Explicit BIP-125 Replace-By-Fee enabled — sender can replace or cancel before confirmation.',
  },
  dust: {
    id: 'dust',
    label: 'dust',
    severity: 'info',
    description:
      'Incoming transfer below the dust threshold (1 USDT/USDC, 0.0001 ETH, 1 TRX, 0.00001 BTC, 0.001 SOL).',
  },
};

const FLAG_PRIORITY = [
  'counterfeit_token',
  'sent_to_lookalike',
  'counterparty_listed',
  'failed',
  'lookalike_known',
  'counterfeit_deployer',
  'lookalike',
  'zero_value',
  'rbf_signaled',
  'dust',
];

export function primaryFlagForTx(flags: string[]): FlagMeta | null {
  if (!flags || flags.length === 0) return null;
  if (
    flags.includes('lookalike') &&
    (flags.includes('zero_value') || flags.includes('dust') || flags.includes('counterfeit_token'))
  ) {
    return {
      id: 'address_poisoning',
      label: 'address poisoning',
      severity: 'warning',
      description: FLAG_META.lookalike.description,
    };
  }
  for (const key of FLAG_PRIORITY) {
    if (flags.includes(key)) {
      return FLAG_META[key];
    }
  }
  const f = flags[0];
  return (
    FLAG_META[f] ?? {
      id: f,
      label: f.replace(/_/g, ' '),
      severity: 'info',
      description: f,
    }
  );
}

export function flagBadgeClass(severity: 'critical' | 'warning' | 'info'): string {
  switch (severity) {
    case 'critical':
      return 'bg-red-500/15 text-red-300 border-red-500/30';
    case 'warning':
      return 'bg-amber-500/15 text-amber-300 border-amber-500/30';
    case 'info':
      return 'bg-zinc-800 text-zinc-400 border-zinc-700';
  }
}

export function shortAddr(addr: string): string {
  if (!addr || addr.length <= 12) return addr;
  return `${addr.slice(0, 6)}…${addr.slice(-4)}`;
}

export function alertAddressLabel(code: PaymentAlert['code'] | string): string {
  switch (code) {
    case 'own_address_eip7702':
      return 'contract';
    case 'own_address_ata_owner':
      return 'owner';
    case 'own_address_ata_delegate':
      return 'delegate';
    case 'own_address_tron_permission':
      return 'signer';
    case 'counterparty_listed':
      return 'counterparty';
    default:
      return 'address';
  }
}

export const PAY_SOURCE_LABELS: Record<string, string> = {
  rpc: 'Chain RPC',
  trongrid: 'TronGrid',
  blockscout: 'Blockscout',
  mempool: 'Esplora (mempool / blockstream)',
  solana_rpc: 'Solana RPC',
  issuer_freeze: 'Issuer freeze (live)',
  eip7702: 'EIP-7702 delegation (live)',
  tron_permission: 'TRON permissions (live)',
  local: 'Local lists (OFAC / MEW / freezes)',
};

const PAY_ERROR_TEXT: Record<string, string> = {
  timeout: 'timeout',
  network_error: 'network error',
  rate_limited: 'rate limited',
  bad_response: 'unexpected response',
  bad_request: 'bad request',
  no_rpc: 'no RPC configured',
  indexed_rpc_disabled: 'indexed RPC disabled on endpoint',
  unavailable: 'unavailable',
};

export function formatPayError(code?: string): string {
  if (!code) return 'unavailable';
  return PAY_ERROR_TEXT[code] ?? code.replace(/_/g, ' ');
}

export function formatTokenAmount(raw: string): string {
  if (!raw) return raw;
  const m = raw.match(/^([+-]?)(\d+)(\.\d+)?$/);
  if (!m) return raw;
  const [, sign, intPart, fracPart = ''] = m;
  const grouped = intPart.replace(/\B(?=(\d{3})+(?!\d))/g, ',');
  return `${sign}${grouped}${fracPart}`;
}

export function recentTransferSourceId(network: PaymentNetwork, asset: PaymentAsset): string {
  if (network === 'btc') return 'mempool';
  if (network === 'sol') return 'solana_rpc';
  if (network === 'tron') return 'trongrid';
  if (asset === 'ETH') return 'blockscout';
  return 'rpc';
}

export function historySourceId(network: PaymentNetwork): string {
  if (network === 'btc') return 'mempool';
  if (network === 'sol') return 'solana_rpc';
  return network === 'tron' ? 'trongrid' : 'blockscout';
}

export function historyMissingLatestTx(
  history:
    | {
        since: string;
        txs: Array<Pick<PaymentTx, 'tx_hash' | 'timestamp'>>;
        scope?: { truncated?: boolean };
      }
    | null
    | undefined,
  latest: Pick<PaymentTx, 'tx_hash' | 'timestamp'> | null | undefined,
): boolean {
  if (!history || !latest?.tx_hash) return false;
  if (latest.timestamp) {
    const latestMs = Date.parse(latest.timestamp);
    if (Number.isFinite(latestMs)) {
      if (history.since) {
        const sinceMs = Date.parse(history.since);
        if (Number.isFinite(sinceMs) && latestMs < sinceMs) {
          return false;
        }
      }
      if (history.scope?.truncated && history.txs.length > 0) {
        let oldestMs = Infinity;
        for (const tx of history.txs) {
          const ms = Date.parse(tx.timestamp);
          if (Number.isFinite(ms) && ms < oldestMs) oldestMs = ms;
        }
        if (Number.isFinite(oldestMs) && latestMs <= oldestMs) {
          return false;
        }
      }
    }
  }
  const needle = latest.tx_hash.toLowerCase();
  return !history.txs.some(tx => tx.tx_hash.toLowerCase() === needle);
}

export function fmtAsOf(iso: string): string {
  if (!iso || iso.length < 19) return iso;
  return `${iso.slice(11, 19)} UTC`;
}

const VALID_ASSETS = new Set<PaymentAsset>(['USDT', 'USDC', 'ETH', 'TRX', 'BTC', 'SOL']);
const VALID_NETWORKS = new Set<PaymentNetwork>(['tron', 'eth', 'arb', 'op', 'base', 'btc', 'sol']);

export function parsePaymentHash(): {
  hasPayHash: boolean;
  asset: PaymentAsset;
  network: PaymentNetwork;
  address: string;
} {
  const def = {
    hasPayHash: false,
    asset: 'USDT' as PaymentAsset,
    network: 'tron' as PaymentNetwork,
    address: '',
  };
  if (typeof window === 'undefined') return def;
  const raw = window.location.hash.replace(/^#/, '');
  if (!raw.startsWith('pay')) return def;
  const qIdx = raw.indexOf('?');
  const qs = qIdx >= 0 ? raw.slice(qIdx + 1) : '';
  const sp = new URLSearchParams(qs);
  const rawAsset = (sp.get('asset') ?? 'USDT').toUpperCase() as PaymentAsset;
  const asset: PaymentAsset = VALID_ASSETS.has(rawAsset) ? rawAsset : 'USDT';
  const supportedNets = PAY_ASSET_NETWORKS[asset];
  const rawNet = (sp.get('network') ?? supportedNets[0]).toLowerCase() as PaymentNetwork;
  const network: PaymentNetwork =
    VALID_NETWORKS.has(rawNet) && supportedNets.includes(rawNet) ? rawNet : supportedNets[0];
  const address = (sp.get('address') ?? '').trim();
  return {
    hasPayHash: true,
    asset,
    network,
    address,
  };
}

// Writes asset/network/address into URL hash only (never localStorage; spec Task 11).
export function writePaymentHash(asset: PaymentAsset, network: PaymentNetwork, address: string): void {
  if (typeof window === 'undefined') return;
  const sp = new URLSearchParams();
  sp.set('asset', asset);
  sp.set('network', network);
  if (address.trim()) {
    sp.set('address', address.trim());
  }
  const nextHash = `#pay?${sp.toString()}`;
  if (window.location.hash !== nextHash) {
    window.history.replaceState(null, '', `${window.location.pathname}${window.location.search}${nextHash}`);
  }
}
