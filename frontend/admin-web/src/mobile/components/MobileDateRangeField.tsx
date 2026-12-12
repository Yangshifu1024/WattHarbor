import dayjs, { type Dayjs } from 'dayjs';

export interface MobileDateRangeFieldProps {
  value?: [Dayjs, Dayjs];
  onChange?: (next?: [Dayjs, Dayjs]) => void;
  showTime?: boolean;
  includeAll?: boolean;
}

type PresetKey = 'all' | 'today' | '7d' | '30d';

function buildPresetRange(preset: PresetKey): [Dayjs, Dayjs] | undefined {
  const now = dayjs();
  if (preset === 'all') return undefined;
  if (preset === 'today') return [now.startOf('day'), now.endOf('day')];
  if (preset === '7d') return [now.subtract(6, 'day').startOf('day'), now.endOf('day')];
  return [now.subtract(29, 'day').startOf('day'), now.endOf('day')];
}

function detectActivePreset(value?: [Dayjs, Dayjs]): PresetKey | 'custom' {
  if (!value) return 'all';
  const [start, end] = value;
  const now = dayjs();
  if (start.isSame(now, 'day') && end.isSame(now, 'day')) return 'today';
  if (start.isSame(now.subtract(6, 'day'), 'day') && end.isSame(now, 'day')) return '7d';
  if (start.isSame(now.subtract(29, 'day'), 'day') && end.isSame(now, 'day')) return '30d';
  return 'custom';
}

/**
 * 移动端时间范围选择器：上方快捷时间胶囊（今天/近7天/近30天/全部），下方双原生日期控件替代双月 RangePicker。
 */
export function MobileDateRangeField({
  value,
  onChange,
  showTime = false,
  includeAll = true,
}: MobileDateRangeFieldProps) {
  const format = showTime ? 'YYYY-MM-DDTHH:mm' : 'YYYY-MM-DD';
  const inputType = showTime ? 'datetime-local' : 'date';
  const startStr = value?.[0]?.format(format) || '';
  const endStr = value?.[1]?.format(format) || '';
  const activePreset = detectActivePreset(value);

  const presets: { key: PresetKey; label: string }[] = [
    ...(includeAll ? [{ key: 'all' as const, label: '全部' }] : []),
    { key: 'today', label: '今天' },
    { key: '7d', label: '近 7 天' },
    { key: '30d', label: '近 30 天' },
  ];

  const handleInputChange = (bound: 'start' | 'end', raw: string) => {
    if (!raw) {
      if ((bound === 'start' && !endStr) || (bound === 'end' && !startStr)) {
        onChange?.(undefined);
        return;
      }
      const fallback = dayjs();
      const nextStart = bound === 'start' ? fallback.startOf('day') : (value?.[0] ?? fallback.startOf('day'));
      const nextEnd = bound === 'end' ? fallback.endOf('day') : (value?.[1] ?? fallback.endOf('day'));
      onChange?.([nextStart, nextEnd]);
      return;
    }
    const parsed = dayjs(raw);
    if (!parsed.isValid()) return;
    if (bound === 'start') {
      const nextStart = showTime ? parsed : parsed.startOf('day');
      const nextEnd = value?.[1] ?? (showTime ? parsed.endOf('day') : parsed.endOf('day'));
      onChange?.(nextStart.isAfter(nextEnd) ? [nextStart, nextStart.endOf('day')] : [nextStart, nextEnd]);
    } else {
      const nextEnd = showTime ? parsed : parsed.endOf('day');
      const nextStart = value?.[0] ?? parsed.startOf('day');
      onChange?.(nextEnd.isBefore(nextStart) ? [nextEnd.startOf('day'), nextEnd] : [nextStart, nextEnd]);
    }
  };

  return (
    <div>
      <div className="wh-mob-date-presets">
        {presets.map((preset) => (
          <button
            key={preset.key}
            type="button"
            className={`wh-mob-pill${activePreset === preset.key ? ' is-active' : ''}`}
            onClick={() => onChange?.(buildPresetRange(preset.key))}
          >
            {preset.label}
          </button>
        ))}
      </div>
      <div className="wh-mob-date-inputs">
        <input
          type={inputType}
          aria-label="开始日期"
          className="wh-mob-native-date"
          value={startStr}
          onChange={(e) => handleInputChange('start', e.target.value)}
        />
        <input
          type={inputType}
          aria-label="结束日期"
          className="wh-mob-native-date"
          value={endStr}
          onChange={(e) => handleInputChange('end', e.target.value)}
        />
      </div>
    </div>
  );
}
