-- 轮换前从原始 JSON 读取旧整数用户号，避免 Lua 舍入大整数；返回轮换前记录。
local value = redis.call('GET', KEYS[1])
if not value then return false end
local record = cjson.decode(value)
if record.digest ~= ARGV[1] then return false end
for i = 3, #ARGV do
  local field = ARGV[i]
  if type(record[field]) == 'number' then
    local original = string.match(value, '"' .. field .. '"%s*:%s*(%d+)%s*[,}]')
    if not original then return false end
    record[field] = original
  end
end
record.digest = ARGV[2]
record.previous = record.previous or {}
table.insert(record.previous, ARGV[1])
if #record.previous > 32 then table.remove(record.previous, 1) end
redis.call('SET', KEYS[1], cjson.encode(record), 'KEEPTTL')
return value
