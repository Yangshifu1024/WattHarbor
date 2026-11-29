"""在 Windows 伪终端中运行用户操作的模拟器入口。"""

import json
import re
import time
from collections import deque
from pathlib import Path
from threading import Thread
from urllib.error import URLError
from urllib.request import Request, urlopen

from winpty import PtyProcess

ROOT = Path(__file__).resolve().parents[2]
CONTROL = "http://127.0.0.1:9191"
STATE = ROOT / ".tmp" / "simulator-rust-2-5348240514082653.json"
POWER_DECIWATTS = 2750
TERMINAL_CONTROL = re.compile(r"\x1b\[[0-?]*[ -/]*[@-~]")


def state():
    try:
        with urlopen(f"{CONTROL}/state", timeout=1) as response:
            return json.load(response)["state"]
    except (URLError, TimeoutError):
        return None


def wait_for(condition, description):
    end = time.monotonic() + 30
    while time.monotonic() < end:
        result = condition()
        if result:
            return result
        time.sleep(0.2)
    raise TimeoutError(description)


def run_simulator(expected_power, update=False):
    output = deque(maxlen=64)
    process = PtyProcess.spawn(
        ["node", "scripts/dev/simulator.mjs", "--number", "2", "--ports", "2"],
        cwd=str(ROOT),
        dimensions=(28, 110),
    )

    def read_terminal():
        try:
            while True:
                output.append(process.read(2048))
        except (EOFError, OSError):
            return

    def terminal_output():
        return "".join(output.copy())

    def terminal_text():
        # WinPTY 会在相邻汉字之间插入光标定位序列。
        return TERMINAL_CONTROL.sub("", terminal_output())

    Thread(target=read_terminal, daemon=True).start()
    try:
        initial = wait_for(state, "控制接口未启动")
        assert initial["ports"]["1"]["power_deciwatts"] == expected_power
        wait_for(lambda: "退出" in terminal_text(), "终端界面未绘制")
        process.write("m")
        wait_for(lambda: "设备操作" in terminal_text(), "终端未打开操作菜单")
        if update:
            body = json.dumps({"type": "power", "port": 1, "power_deciwatts": POWER_DECIWATTS}).encode()
            request = Request(f"{CONTROL}/events", body, headers={"Content-Type": "application/json"})
            with urlopen(request, timeout=5) as response:
                assert json.load(response)["state"]["ports"]["1"]["power_deciwatts"] == POWER_DECIWATTS
        process.write("q")
        wait_for(lambda: not process.isalive(), "模拟器未响应终端退出")
        assert process.exitstatus == 0
        assert STATE.is_file()
    except Exception:
        print(terminal_output()[-4000:])
        raise
    finally:
        process.close(force=True)


if __name__ == "__main__":
    # CI 使用空工作区。重复运行时沿用相同状态文件来验证重启恢复。
    assert not STATE.exists()
    run_simulator(1500, update=True)
    run_simulator(POWER_DECIWATTS)
    print("Windows 启动脚本、TUI 操作与端口功率恢复验证通过")
