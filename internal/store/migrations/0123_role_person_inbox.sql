-- 0123_role_person_inbox: a message to a role a person performs that
-- asks nothing is consumed when it is recorded (design §19.2), so the
-- ones still pending are consumed here. A request, a verify and any
-- message with an ask stay pending in role_inbox.state.
UPDATE role_inbox SET state = 'consumed'
WHERE state = 'pending'
    AND role_id IN (SELECT id FROM roles WHERE performer = 'person')
    AND event_id IN (
        SELECT m.event_id FROM role_messages m JOIN events e ON e.id = m.event_id
        WHERE e.kind = 'role_message' AND m.kind NOT IN ('request', 'verify') AND m.ask = '');
