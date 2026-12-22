-- 0135_role_message_still_owed: a foreman reply's standing note (roles.md
-- §8): what the foreman still owes the requester after the reply, folded to
-- one line; NULL = not given, '' = clears the conversation's standing one. Written by the foreman's reply alone.
ALTER TABLE role_messages ADD COLUMN still_owed TEXT; -- NULL = not given, '' = cleared (roles.md §8); the standing note of a conversation is the newest foreman reply's, to a delivery request of the project, whose column is not NULL
