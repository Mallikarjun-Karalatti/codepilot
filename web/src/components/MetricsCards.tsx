import React from 'react';
import { RepositoryStats } from '../types';

interface MetricsCardsProps {
  stats: RepositoryStats;
}

export const MetricsCards: React.FC<MetricsCardsProps> = ({ stats }) => {
  const formatMs = (value: number | null | undefined) =>
    typeof value === 'number' ? value.toFixed(2) : '—';

  const fileCount = stats.filesScanned ?? stats.filesIndexed ?? null;
  const chunkCount = stats.chunksEmbedded ?? stats.chunksTotal ?? null;
  const sampleCount = stats.sampleCount ?? stats.retrieval?.sampleCount ?? null;
  const cachePct =
    stats.filesScanned != null && stats.filesScanned > 0 && stats.filesUnchanged != null
      ? `${((stats.filesUnchanged / stats.filesScanned) * 100).toFixed(0)}%`
      : '—';

  return (
    <div style={{ display: 'grid', gridTemplateColumns: 'repeat(4, 1fr)', gap: '16px', marginBottom: '20px' }}>
      <div className="glass-panel" style={{ padding: '16px 20px' }}>
        <div style={{ fontSize: '11px', fontWeight: 600, color: 'var(--text-muted)', textTransform: 'uppercase', marginBottom: '6px' }}>
          Repository Target
        </div>
        <div style={{ fontSize: '16px', fontWeight: 700, color: 'var(--text-primary)', textOverflow: 'ellipsis', overflow: 'hidden', whiteSpace: 'nowrap' }}>
          {stats.repositoryId}
        </div>
        <div style={{ fontSize: '12px', color: '#38bdf8', marginTop: '4px' }}>
          {fileCount != null ? `${fileCount} source files indexed` : 'File count unavailable'}
        </div>
      </div>

      <div className="glass-panel" style={{ padding: '16px 20px' }}>
        <div style={{ fontSize: '11px', fontWeight: 600, color: 'var(--text-muted)', textTransform: 'uppercase', marginBottom: '6px' }}>
          AST Chunks
        </div>
        <div style={{ fontSize: '24px', fontWeight: 800, color: '#4ade80' }}>
          {chunkCount != null ? chunkCount : '—'}
        </div>
        <div style={{ fontSize: '12px', color: 'var(--text-muted)', marginTop: '4px' }}>
          {stats.indexSizeBytes != null
            ? `${(stats.indexSizeBytes / (1024 * 1024)).toFixed(2)} MB vector index`
            : 'Index size not measured'}
        </div>
      </div>

      <div className="glass-panel" style={{ padding: '16px 20px' }}>
        <div style={{ fontSize: '11px', fontWeight: 600, color: 'var(--text-muted)', textTransform: 'uppercase', marginBottom: '6px' }}>
          Retrieval Latency (p50 / p99)
        </div>
        <div style={{ fontSize: '24px', fontWeight: 800, color: '#fbbf24' }}>
          {formatMs(stats.p50LatencyMs)}{' '}
          <span style={{ fontSize: '14px', fontWeight: 500, color: 'var(--text-muted)' }}>
            / {formatMs(stats.p99LatencyMs)} ms
          </span>
        </div>
        <div style={{ fontSize: '12px', color: sampleCount != null && sampleCount > 0 ? '#10b981' : 'var(--text-muted)', marginTop: '4px' }}>
          {sampleCount == null
            ? 'Demo sample data'
            : sampleCount === 0
              ? 'No retrieval samples yet'
              : `${sampleCount} samples recorded`}
        </div>
      </div>

      <div className="glass-panel" style={{ padding: '16px 20px' }}>
        <div style={{ fontSize: '11px', fontWeight: 600, color: 'var(--text-muted)', textTransform: 'uppercase', marginBottom: '6px' }}>
          Incremental Cache
        </div>
        <div style={{ fontSize: '24px', fontWeight: 800, color: '#818cf8' }}>
          {cachePct}
        </div>
        <div style={{ fontSize: '12px', color: 'var(--text-muted)', marginTop: '4px' }}>
          {cachePct === '—' ? 'Loaded from persisted index' : 'Files unchanged on last index'}
        </div>
      </div>
    </div>
  );
};
