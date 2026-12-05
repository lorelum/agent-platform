"""Stop PID 1 with its process owner. Never restart the bridge in place."""

import os
import signal

from supervisor import events
from supervisor.states import SupervisorStates


def configure(supervisord):
    def stop_container(event):
        if (event.process.config.name == "worker-bridge"
                and supervisord.options.mood == SupervisorStates.RUNNING):
            os.kill(os.getpid(), signal.SIGTERM)

    events.subscribe(events.ProcessStateExitedEvent, stop_container)
    events.subscribe(events.ProcessStateFatalEvent, stop_container)
    events.subscribe(events.ProcessStateStoppedEvent, stop_container)
    return None
