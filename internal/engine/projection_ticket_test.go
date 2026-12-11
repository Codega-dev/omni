package engine

// projectionTicketDSL is stampedTicketDSL plus one change: the Designs
// kind's extension carries a description text column and a data jsonb
// column, both optional.
const projectionTicketDSL = `
table Users {
  id uuid pk default(gen_random_uuid())
  email text unique
}

table Groups {
  id uuid pk default(gen_random_uuid())
  name text
}

table Tickets {
  id uuid pk default(gen_random_uuid())
  group_id uuid ->Groups.id filter
  kind text filter sort default('ticket')
  path ltree filter sort
  parent_id uuid ? ->Tickets.id filter
  title text filter sort
  state_id uuid ? filter
  owner_user_id uuid ->Users.id filter
  assignee_id uuid ? ->Users.id filter
  @scoped
}

ticket Designs {
  name text filter
  description text ?
  data jsonb ?
}
`
