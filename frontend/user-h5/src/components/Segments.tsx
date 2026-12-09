import { useState } from 'react';

/** 三个常用筛选等分显示，更多选项保留原有索引与查询参数。 */
export function Segments({
  labels,
  selected,
  onSelect,
}: {
  labels: string[];
  selected: number;
  onSelect: (index: number) => void;
}) {
  const [expanded, setExpanded] = useState(false);
  const primaryCount = 3;

  function select(index: number) {
    setExpanded(false);
    onSelect(index);
  }

  function option(label: string, index: number, extra = false) {
    const active = selected === index;
    return (
      <button
        type="button"
        key={label}
        className={(extra ? 'filter-choice' : 'filter-tab') + (active ? ' current' : '')}
        aria-label={active ? `${label}，已选中` : label}
        onClick={() => select(index)}
      >
        {label}
      </button>
    );
  }

  return (
    <>
      <div className="filter-tabs">
        {labels.slice(0, primaryCount).map((label, index) => option(label, index))}
        {labels.length > primaryCount && (
          <button
            type="button"
            className={'filter-tab filter-more' + (selected >= primaryCount ? ' current' : '')}
            aria-label={(expanded ? '收起' : '展开') + '更多状态'}
            onClick={() => setExpanded(!expanded)}
          >
            {selected >= primaryCount ? labels[selected] : '更多状态'}
            <span className="filter-caret">{expanded ? '▴' : '▾'}</span>
          </button>
        )}
      </div>
      {expanded && (
        <div className="filter-options">
          {labels.slice(primaryCount).map((label, index) => option(label, index + primaryCount, true))}
        </div>
      )}
    </>
  );
}
