-- Inspect every consumer group before trimming. The result is a conservative
-- MINID: no group may have an unread entry or pending entry below it.
local key = KEYS[1]
local expected = ARGV[1]
local limit = tonumber(ARGV[2])
local apply = ARGV[3] == '1'

local function id_less(a, b)
    local am, as = string.match(a, '^(%d+)%-(%d+)$')
    local bm, bs = string.match(b, '^(%d+)%-(%d+)$')
    if not am or not bm then error('invalid stream ID returned by Redis') end
    if #am ~= #bm then return #am < #bm end
    if am ~= bm then return am < bm end
    if #as ~= #bs then return #as < #bs end
    return as < bs
end

local function decimal_increment(value)
    local digits = {}
    local carry = 1
    for i = #value, 1, -1 do
        local digit = string.byte(value, i) - 48 + carry
        if digit >= 10 then digit = digit - 10 else carry = 0 end
        digits[i] = string.char(48 + digit)
    end
    if carry == 1 then table.insert(digits, 1, '1') end
    return table.concat(digits)
end

-- Produce the exact successor without Lua numeric conversion (stream IDs may
-- exceed IEEE-754's exact integer range).
local function id_successor(id)
    local ms, seq = string.match(id, '^(%d+)%-(%d+)$')
    if not ms or not seq then error('invalid stream ID returned by Redis') end
    if seq ~= '18446744073709551615' then
        return ms .. '-' .. decimal_increment(seq)
    end
    if ms == '18446744073709551615' then return nil end
    return decimal_increment(ms) .. '-0'
end

local groups = redis.call('XINFO', 'GROUPS', key)
if #groups == 0 then return {'skip', 'no-groups', 0} end

local found = false
local safe = nil
for _, group in ipairs(groups) do
    local name, delivered
    for i = 1, #group, 2 do
        if group[i] == 'name' then name = group[i + 1]
        elseif group[i] == 'last-delivered-id' then delivered = group[i + 1] end
    end
    if name == expected then found = true end
    if not delivered then error('group missing last-delivered-id') end
    if not safe or id_less(delivered, safe) then safe = delivered end

    -- XPENDING's summary minimum includes pending work even if the group's
    -- last-delivered-id has subsequently advanced.
    local pending = redis.call('XPENDING', key, name)
    if pending[1] > 0 then
        local minimum = pending[2]
        if not safe or id_less(minimum, safe) then safe = minimum end
    end
end

if not found then return {'skip', 'expected-group-missing', 0} end
if not safe or safe == '0-0' then return {'skip', 'no-acknowledged-boundary', 0} end
-- The candidate is the minimum across every group's delivered ID and
-- earliest pending ID. Advance by one only when no pending entry is at or
-- before it, so fully acknowledged tails can include the boundary itself.
-- Approximate MINID with LIMIT bounds work per invocation.
local cutoff = safe
local has_pending = false
for _, group in ipairs(groups) do
    local name
    for i = 1, #group, 2 do
        if group[i] == 'name' then name = group[i + 1] end
    end
    local pending = redis.call('XPENDING', key, name)
    if pending[1] > 0 and not id_less(safe, pending[2]) then
        has_pending = true
    end
end
if not has_pending then cutoff = id_successor(safe) or safe end
if not apply then return {'ready', cutoff, 0} end
local trimmed = redis.call('XTRIM', key, 'MINID', '~', cutoff, 'LIMIT', limit)
return {'trimmed', cutoff, trimmed}
