# What a line of stage3-streams.tsv may say (its EDIT): a program over its
# base's records (an array; the base is a story the control loop and the
# store wrote). An id is the story's own; records put in get
# none. The ids are given again afterwards, in line order, unless IDS is
# "kept".
def upto($n): map(select(.id == null or .id <= $n)); # what there is when item 3 judges: upto(31)
def drop($ids): map(select(.id as $i | $ids | index($i) | not));
def after($id; $new): (map(.id) | index($id)) as $k | .[:$k + 1] + $new + .[$k + 1:];
def before($id; $new): (map(.id) | index($id)) as $k | .[:$k] + $new + .[$k:];
def moveafter($id; $ref): (map(select(.id == $id))) as $x | drop([$id]) | after($ref; $x);
def movebefore($id; $ref): (map(select(.id == $id))) as $x | drop([$id]) | before($ref; $x);
def change($id; f): map(if .id == $id then f else . end);
def twin($id): map(select(.id == $id) | del(.id)); # the same record again, as the server would write a second one
def up($a; $run): {agent: $a, source: "server", type: "pod_started", payload: {pod_run: $run, harness: "pi", image: "img"}};
def up($a; $run; $at): up($a; $run) + {at: $at}; # with the time its run started
def swap($x; $y): map(.agent |= (if . == $x then $y elif . == $y then $x else . end)); # the two agents trade names
def down($a; $run; $why): {agent: $a, source: "server", type: "pod_stopped", payload: {pod_run: $run, reason: $why}};
def st($a; $t; $state): {agent: $a, turn: $t, source: "server", type: "turn_state", payload: {state: $state}};
def ab($a; $t): {agent: $a, turn: $t, source: "server", type: "turn_abort", payload: {by: {type: "user", id: "dv_1"}, reason: "requested"}};
