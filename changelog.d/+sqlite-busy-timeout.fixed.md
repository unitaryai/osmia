SQLite connections retain their lock wait timeout when replaced, so concurrent controller writes can wait for each other during release recovery.
