"""Lab-only loader for synthetic requests. Never accept arbitrary headers."""
import re
from aiperf.dataset.loader.mooncake_trace import MooncakeTraceDatasetLoader


class ElidaLoader(MooncakeTraceDatasetLoader):
    def _build_turn(self, trace, prompt):
        if not re.fullmatch(r"lab-[0-9]+", trace.session_id or "") or not trace.messages:
            raise ValueError("expected numeric lab session and complete payload")
        headers = {"X-Session-ID": trace.session_id}
        if trace.extra:
            if set(trace.extra) != {"replica"} or trace.extra["replica"] not in ("gpu-a", "gpu-b"):
                raise ValueError("unrecognized lab assignment")
            headers["X-Backend"] = trace.extra["replica"]
        turn = super()._build_turn(trace, prompt)
        turn.extra_body = dict(max_tokens=8, temperature=0, tool_choice="none")
        turn.extra_headers = headers
        return turn
