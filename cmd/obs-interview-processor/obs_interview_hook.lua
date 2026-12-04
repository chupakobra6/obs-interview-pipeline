obs = obslua

local processor_path = "__PROCESSOR_PATH__"
local config_path = "__CONFIG_PATH__"
local processor_error_log_path = "__PROCESSOR_ERROR_LOG_PATH__"

local function shell_quote(value)
    return "'" .. string.gsub(value, "'", "'\\''") .. "'"
end

local function prompt_recording(path)
    if path == nil or path == "" then
        obs.script_log(obs.LOG_ERROR, "OBS Interview: last recording path is empty")
        return
    end
    if not obs.os_file_exists(path) then
        obs.script_log(obs.LOG_ERROR, "OBS Interview: last recording file is missing")
        return
    end
    if not obs.os_file_exists(processor_path) then
        obs.script_log(obs.LOG_ERROR, "OBS Interview: prompt worker is missing; check the pipeline installation")
        return
    end

    local request = shell_quote(processor_path)
        .. " prompt --config " .. shell_quote(config_path)
        .. " " .. shell_quote(path)
    local log = shell_quote(processor_error_log_path)
    -- The launch result belongs to the detached shell. OBS waits only for dispatch.
    local command = "umask 077; log_status=0; "
        .. "( : >> " .. log .. " ) 2>/dev/null || log_status=3; "
        .. "( " .. request
        .. " || { code=$?; printf '%s OBS Interview: processing prompt failed (exit %s)\\n'"
        .. " \"$(/bin/date -u +%Y-%m-%dT%H:%M:%SZ)\" \"$code\" >> " .. log .. "; }"
        .. " ) </dev/null >/dev/null 2>&1 & "
        .. "[ \"$?\" -eq 0 ] || exit 1; exit \"$log_status\""
    local status, _, code = os.execute(command)
    if status == true or status == 0 then
        obs.script_log(obs.LOG_INFO, "OBS Interview: requested processing prompt")
    elseif code == 3 or status == 3 * 256 then
        obs.script_log(obs.LOG_ERROR, "OBS Interview: requested processing prompt, but processor-error.log is unavailable")
    else
        obs.script_log(obs.LOG_ERROR, "OBS Interview: could not dispatch the processing prompt")
    end
end

local function on_frontend_event(event)
    if event == obs.OBS_FRONTEND_EVENT_RECORDING_STOPPED then
        prompt_recording(obs.obs_frontend_get_last_recording())
    end
end

function script_description()
    return "После остановки записи предлагает сжать и расшифровать файл; исходник и режим аудио выбираются в диалоге."
end

function script_properties()
    local props = obs.obs_properties_create()
    obs.obs_properties_add_path(props, "config_path", "Конфигурация", obs.OBS_PATH_FILE, "JSON (*.json)", config_path)
    return props
end

function script_defaults(settings)
    obs.obs_data_set_default_string(settings, "config_path", config_path)
end

function script_update(settings)
    config_path = obs.obs_data_get_string(settings, "config_path")
end

function script_load(settings)
    script_update(settings)
    obs.obs_frontend_add_event_callback(on_frontend_event)
    obs.script_log(obs.LOG_INFO, "OBS Interview hook loaded")
end

function script_unload()
    obs.obs_frontend_remove_event_callback(on_frontend_event)
end
